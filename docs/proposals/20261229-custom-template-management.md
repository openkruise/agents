---
title: Custom template management in sandbox-manager
authors:
  - "@ywExcellent"
reviewers: []
creation-date: 2026-12-29
last-updated: 2026-12-29
status: provisional
see-also:
  - "/docs/proposals/20260916-sandbox-template-build-and-e2b-compatibility.md"
  - "/docs/proposals/20261021-neutral-sandbox-contract.md"
---

# Custom template management in sandbox-manager

## Summary

A team can submit a complete workload once, wait for the template to become
Ready, and pass the returned template ID to an existing Sandbox client. A
second key for the same team can read, use or delete it. The caller needs
neither a build context nor a pool.

On Kubernetes a single request creates one submitted `SandboxTemplate`
Version. The existing controller publishes readiness. The same catalog and
delivery code serve Versions created by either API. A backend with its own
template store can expose these operations without running build workers
or implementing the E2B build protocol.

- [Motivation](#motivation)
- [User contract](#user-contract)
- [Backend contract](#backend-contract)
- [Kubernetes implementation](#kubernetes-implementation)
- [Compatibility and trade-offs](#compatibility-and-trade-offs)
- [Rollout and tests](#rollout-and-tests)

## Motivation

Today `Infrastructure.ListTemplates` reads SandboxSets. E2B separately calls
`TemplateBuildProvider.ListTemplateCatalog` to get template groups. A backend
that stores complete templates has nowhere to return a private, still-building
template without also looking like a pool or implementing Draft and upload
operations. A multi-container definition also cannot be expressed through
the existing single-image reservation.

The first release covers create, get, list and delete, plus Sandbox delivery
from the result. Editing, a version API, moving a template between
backends, changing E2B build semantics, a new CRD and a new logical template
object are out of scope. A *logical template* below means a name in a team
and backend, projected from existing backend data.

## User contract

### Create and use

The Custom Template API serves `/v1/templates` on a dedicated HTTP listener.
Set `--custom-template-port=8081` after configuring workload admission and
API key authentication. The CLI default is 0. With a zero port or disabled
authentication, the listener stays off and does not reserve a port.
The listener shares Manager, key storage, readiness and shutdown with
the control API. The E2B listener does not register these routes.

The test deployment routes `/v1/templates` and its subpaths to port 8081.
Clients retain the scheme, host and external port of the E2B URL and use
the root path for templates. For example, with an E2B base URL of
`https://example.com:8443/kruise/api`, a template request goes to
`https://example.com:8443/v1/templates`. Sandbox requests keep their
original prefix and listener.

The API derives the namespace from the authenticated team name. The admin
team uses the manager's system namespace for templates. Do not issue keys
for a separate team named after that namespace. A request cannot supply a
namespace, owner, backend credentials or a storage object ID.

A Kubernetes request with an application and a sidecar could look like this.

```http
POST /v1/templates
Content-Type: application/json

{
  "name": "python-dev",
  "spec": {
    "containers": [
      {"name": "app", "image": "python:3.12-slim", "command": ["sleep", "infinity"]},
      {"name": "sidecar", "image": "busybox:1.37", "command": ["sleep", "86400"]}
    ]
  }
}
```

A single-backend deployment can keep the name as the public ID.

```http
HTTP/1.1 201 Created
Location: /v1/templates/python-dev
Content-Type: application/json

{"name":"python-dev","templateId":"python-dev","backend":"k8s","status":"Pending"}
```

Poll `Location` until `Ready`. Pass the exact `templateId` to
`Sandbox.create(template=template.id)`. IDs can carry backend routing
information. Clients keep the display name separate, escape the ID as one
path segment and never derive a Build ID from it.

| Operation | Result |
| --- | --- |
| `POST /v1/templates` | `201` with the accepted summary and a routable `Location`. Return immediately, including when the backend is already Ready. |
| `GET /v1/templates/{ref}` | `200` with one summary, including pending and failed templates. An empty lookup after the visibility wait returns `404`. |
| `GET /v1/templates` | `200` with an array, one row per visible backend and name. Sort by name then backend. A backend filter restricts the scope. |
| `DELETE /v1/templates/{ref}` | `204` for accepted deletion or an empty selection. An ambiguous reference or changed target returns `409`. |

Summaries carry `name`, `templateId`, `status` and an optional `message`.
Omit `backend` to use the deployment default or specify `k8s` once.
An empty, null, repeated or unsupported selector returns `400` before
any write. Status values are `Pending`, `Building`, `Ready`, `Failed` and
`Unknown`. The Custom API exposes no version list. A failed build can be
inspected and deleted. Get and list never return the raw workload,
credentials or private backend diagnostics.

Once the cache observes that all versions of a template are marked for
deletion, GET returns `404` and the list omits the template. Cleanup can
still be in progress.

Business labels and annotations can be set on the template and on PVC
templates for generic ephemeral volumes. Both reject metadata keys under
`agents.kruise.io` or its subdomains.
The flat `spec` contains PodSpec-style fields alongside `volumeClaimTemplates`,
`persistentContents`, `runtimes`, `pauseStrategy` and `checkpoint`. Validate
unknown fields, field shapes and reserved metadata before dispatch. Each
adapter rejects unsupported fields with their public field paths before a
write. No silent loss of sidecars, security settings, volume bindings or
persistence policy. Phase one excludes file uploads and executable build
recipes from this route. Kubernetes static templates accept omitted or
disabled capture. Service account token mounting is disabled. Operators
must restrict secret access, volumes and Pod security through admission.

Set `TEMPLATE_ORIGIN` to the Ingress origin (for example,
`https://example.com:8443`) or the direct listener address. Submit a
definition and poll the returned name on this single-backend deployment.

```sh
curl -i -H "X-API-Key: $E2B_API_KEY" -H 'Content-Type: application/json' \
  -d '{"name":"demo","spec":{"containers":[{"name":"app","image":"busybox","command":["sleep","3600"]}]}}' \
  "$TEMPLATE_ORIGIN/v1/templates"
curl -H "X-API-Key: $E2B_API_KEY" "$TEMPLATE_ORIGIN/v1/templates/demo"
```

### Selection and access

This release uses the single backend configured in Manager. On Kubernetes
the API returns `k8s` and uses the logical template name as the public ID.
If a team recreates a template under the same name, an old ID can refer
to the replacement. Never replay an uncertain delete after recreation.

Backend registration and cross-backend lookup ship separately. The table
below describes the integration contract for that later work.

A key authenticates a team. All authorized keys for that team share the
same template scope. Sandbox ownership rules remain independent. A public
ID selects a backend within that scope and grants no access by itself.

| Input | Decision |
| --- | --- |
| Create a template | Custom can select a backend. Omission and E2B reservation use the deployment default, initially Kubernetes. Check duplicates only in the chosen backend. |
| Qualified ID or explicit backend | Address only that backend. Reject contradictory selectors. Never retry against another backend. |
| Bare template name for get, delete or Sandbox creation | Probe the authorized backends concurrently. A single match selects it. Two matches produce `409` even if one is pending. |
| All probes miss | Use the operation's absence semantics. Preserve existing pool and snapshot resolution for eligible legacy Sandbox sources. |
| A probe fails or times out | Propagate the failure if uniqueness cannot be established. A failed read cannot authorize a delete or select a different backend. |

The API translates protocol selectors into Manager inputs. The shared
backend routing work owns registration, the selector encoding, the
deployment default and ID parsing. The wire examples use `backend` in the
create body and `?backend=` on Custom reads and deletes. Multi-backend
deployments must issue distinct routable IDs for same-name templates. A
bare invalid name, unknown backend or invalid field gives `400`. An
unavailable configured backend gives `503`. Preserve E2B's existing error
mapping for its legacy operations.

A normal name lookup counts existence independently of readiness. The
backend may reject delivery even when the name exists. A bare UUID is a name.
Preserve the original source for the selected adapter so it can resolve
a tagged or pinned template reference or a snapshot.

## Backend contract

### Separate pools from templates

Move the current SandboxSet-backed `HasTemplate`, `GetTemplate` and
`ListTemplates` to optional `PoolProvider.HasPool`, `GetPool` and `ListPools`.
Preserve the existing read scopes, including admin scope, `NoWait`,
pool lookup errors and legacy fallbacks. An absent pool capability means
no pool entries. A failed pool read remains an error. Only E2B presents
pools as public templates. Custom management never deletes a pool.
Wrappers that expose pools must forward `PoolProvider` explicitly when
they embed only `Infrastructure`.

### List logical templates

`Infrastructure.ListTemplates` returns logical template summaries.
Kubernetes reuses the grouping from `ListTemplateCatalog`. Named E2B
detail requests continue to use that catalog. For a list request, E2B
combines one pool list with one template list. Reading the catalog again
would duplicate every Version group.

Keep the remaining `TemplateBuildProvider` methods optional. Draft
reservation, upload preparation, submission, exact Build status, selection,
history, tags and per-Build deletion keep their current callers. Other
backends can provide template management without implementing the Build
protocol.

### Management interface

The interface below shows only the affected methods.

```go
type Infrastructure interface {
    CreateTemplate(ctx context.Context, opts CreateTemplateOptions) (TemplateInfo, error)
    GetTemplate(ctx context.Context, opts GetTemplateOptions) (TemplateInfo, error)
    ListTemplates(ctx context.Context, namespace string) ([]TemplateInfo, error)
    DeleteTemplate(ctx context.Context, opts DeleteTemplateOptions) error
}
```

- `CreateTemplateOptions` contains the selected namespace, normalized name,
  business labels and annotations, and a `TemplateDefinition`. Each call
  reaches one backend. Manager owns cross-backend decisions.
- `TemplateDefinition` carries a versioned, validated workload document
  for the Pod fields and claim templates, plus neutral persistence values,
  runtime names, pause options and optional checkpoint settings. Keep the
  distinction between an omitted checkpoint and an explicit disable.
  The document contains workload data only. HTTP envelopes, Kubernetes
  clients, PodSpec objects, CRs and provider SDK types stay outside the
  root contract. Adapters decode the workload into their local types.
- Extend `TemplateInfo` with `State`, `Message`, `Deliverable`, `UpdatedAt`,
  an opaque detail-time `Revisions` map for conditional deletion and optional
  `Catalog *TemplateBuildGroup`. Retain `Namespace`, `Name`, `Resources`, `CreatedAt`
  and `Terminating`. Derive all fields from one observation. The API
  formats public IDs and reports the configured Kubernetes backend.
  Reuse the existing group. Only named reads include `Builds`. Listing
  templates requires no per-row history queries.
- `GetTemplate` includes in-progress and failed records. On Kubernetes,
  a detail request briefly retries an empty informer result after creation.
  A lookup error propagates to the caller. An empty result after the wait
  maps to the domain not-found error. Deletion sets `NoWait` on the
  lookup to use only the initial selection.
- `DeleteTemplateOptions` carries namespace, name and the selected revisions.
  The revisions protect the targets observed during this request. A retry
  from a client by name is a new operation.

`State` reports latest progress. `Deliverable` reports whether a Sandbox
can use the current default. Kubernetes uses `LatestBuild` for progress
and `Build` for delivery resources. The earliest visible Version supplies
`CreatedAt`. For example, an older Ready Build and a newer failed Build
produce one row with `Failed` and `Deliverable=true`. E2B V2 still shows
the older default and latest failure. An unready-only group has no
deliverable default. Custom reports `Failed` if the latest Build reached
`Ready` but the group has no deliverable Build. It only publishes safe
failure descriptions.

Template and Sandbox views use the same per-container resource units from
`pkg/sandboxresource`. E2B rounds the aggregate for display. Manager applies
quota at Sandbox admission using the effective container limits, rounding
memory up per container. Creating or listing a template consumes no Sandbox
quota.

The [E2B response schemas](https://github.com/e2b-dev/E2B/blob/main/spec/openapi.yml)
require Build fields on each list entry. E2B lists retain legacy pools
and include templates with a Build catalog, including Kubernetes Versions
created through Custom. A backend without Builds can omit `Catalog`. Its templates
remain available through Custom. E2B support for such a backend requires
a consistent mapping for listing, detail, aliases and deletion.

## Kubernetes implementation

1. Allocate a UUID for the Build and name the Version `st-<UUID>`.
   Keep the logical name in `LabelTemplateName`. Use `templateScopeLabels`
   with no worker ID for a static definition. Reject overrides of selector
   labels, reserved domains, identity and controller-owned metadata.
2. Require container images before creation because the Build API permits
   image-free Drafts. The adapter checks static workload restrictions and
   creates one `SandboxTemplate` with `spec.backend: k8s`. The existing
   [admission webhook](../../pkg/webhook/sandboxtemplate/validating/sandboxtemplate_create_update.go)
   validates the Pod template, volume mounts and Reclaim settings. Keep the
   existing runtime injection policy and skip Draft reservation and upload.
3. The existing [Version reconciler](../../pkg/controller/sandboxtemplate/controller.go)
   publishes static Ready when there are no steps and capture is disabled.
   This indicates a submitted static definition, without an image pull or
   a validation Sandbox. Keep `buildReadiness` checks for generation,
   artifacts and deletion. Reject unsupported capture requests up front.
   The initial static path makes no promise about arbitrary multi-container
   capture through the current single-business-container worker.
4. For Sandbox creation, pass the selected namespace and one `Source` to
   `CreateSandbox`. Reuse `resolveBuildRef` and the pinned UID and artifact
   checks. Static templates follow the existing claim path, including
   compatible warm stock and the cold start fallback. Keep the selected
   Version pinned across retries.
5. Select the visible Version names and UIDs once from the informer for
   a delete. Skip the detail wait and reuse conditional Version deletion.
   A missing Version or an empty selection succeeds. A UID mismatch
   returns a conflict. A partial failure leaves accepted deletions in
   effect. A Version added after selection survives this request.

Kubernetes reads are eventually consistent. A delete immediately after a
create can miss a Version that has yet to reach the replica's informer.
A `204` acknowledges the observed selection.

Neither a delivered Sandbox nor a referencing SandboxSet blocks deletion.
Both survive it. A pool may fail to replenish until its reference is fixed.
Custom and E2B share the group, so deleting a name can remove Versions
created by either entry point. Customer-created snapshots have their own
lifecycle.

## Compatibility and trade-offs

**Names.** Reuse the installed community template-name validation and
reserve `tags` and `aliases` on the public routes. Names normalize to
lowercase, allow internal hyphens and underscores, and are 1–63 characters
long. Dots are valid in tags only.
A backend may impose stricter creation rules. Do not rewrite characters
or silently route a rejected creation elsewhere. A backend that cannot
represent a syntactically valid name can exclude it from bare-name probing
only when it can prove absence.

A template name can match another group's Build UUID. As in
[#1434](https://github.com/openkruise/agents/pull/1434), Sandbox creation
resolves a bare name to its own group. Use `<name>:<buildID>` to pin a
specific Build or `<name>:<tag>` to select a tag. Custom management
accepts names only.

**Legacy sources.** Before Custom creation or E2B Build reservation, Manager
checks the selected backend for a visible pool name or snapshot ID matching
the template name. A match returns `409`. A lookup failure stops the write.
This uses the same scope as Sandbox creation. On Kubernetes, teams see their
own namespace and admins can see pools and snapshots across the cache, even
though their templates are stored in the system namespace.

**Duplicate creation.** A Custom request creates one Version and returns
`409` for an observed existing group, including a pending or failed one.
E2B can still add Versions. There is no cross-API name lock. An informer
lookup followed by a random-ID create cannot guarantee a single winner
across replicas. Concurrent requests can create multiple Versions before
the informer observes the first write. The list still shows one row per
name. Each Version receives a fresh ID, including after recreation.

**Privilege boundary.** A complete Pod-style request is more expressive
than an image reservation. Restrict exposure to authenticated deployments
with workload admission in place. Reject disallowed host access, identity,
secret and storage use under the team's policy. Apply backend validation
and admission to delivered Sandboxes as well. Fail closed on unavailable
authorization. Return sanitized causes and field paths.

**Alternatives.** A separate template controller or name object would
duplicate readiness and introduce a second lifecycle. Extending the Draft
protocol to accept every workload would require every backend to support
an upload worker. Making pools writable through template CRUD would change
legacy ownership. The proposed split avoids all three costs.

## Rollout and tests

| Area | Verification |
| --- | --- |
| Legacy pools | Preserve E2B V1/V2 lists, details, aliases, admin scope, conflict checks and create fallback. |
| Template list | Show one row per group. Preserve creation time, default resources and latest status. Show entries without a catalog only in Custom. |
| Detail and deletion | Cover pending and failed groups, empty selections, read failures, UID replacement, concurrent reservations and surviving Sandboxes. |
| Creation | Check multi-container delivery, reserved PVC metadata, admission errors, duplicate names and informer lag. |
| Custom API | Check listener isolation, team sharing and isolation, backend validation, polling by ID, safe failure messages and repeated deletes. |

Land the server contract before enabling the Python client by default.
The client can reuse E2B connection settings, auth and timeouts. It must
accept a routable ID distinct from the name and poll that ID within the
caller's deadline. Never retry ambiguous POST or DELETE automatically.

Deploy the compatible controller and webhook before enabling writes. No
CRD migration or backfill is required. Disabling the custom listener stops
new API operations. Existing submitted Versions remain consumable through
compatible E2B paths. Before downgrading, check names and Build IDs against
the target release. Older readers may reject newer spellings.
