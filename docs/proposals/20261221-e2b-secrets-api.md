---
title: Opt-in E2B Secrets API
authors:
  - "@TBD"
reviewers:
  - "@TBD"
creation-date: 2026-12-21
last-updated: 2026-12-21
status: provisional
---

# Opt-in E2B Secrets API

| Metadata | Details |
|----------|---------|
| **Status** | Provisional |
| **Created** | 2026-12-21 |
| **Related Components** | sandbox-manager, Agentio (EPE) |

## Summary

This proposal adds the E2B-compatible Secrets API (`/secrets`) to
sandbox-manager behind a startup flag, stores each secret as a Kubernetes
Secret object in one system namespace, and lets a sandbox reference a secret
from its outbound network rules through a placeholder such as
`${e2b.secrets.<name>}`. sandbox-manager validates the placeholder and records
the team on the Sandbox; the placeholder is replaced with the secret value by
Agentio when the request leaves the sandbox. No CRD changes and no new service
are introduced.

## Motivation

E2B's SDK exposes `Secret` creation, listing, update and deletion, and allows
network rules to reference secrets by placeholder. This repository has no
`/secrets` routes, and Agentio currently renders `${e2b.secrets.x}` as a
plain header value, so a user who writes a placeholder today sends the
placeholder text to the destination service instead of the secret.

The Secrets API is opt-in because, like the volume API, not every deployment
wants to expose another management surface. The data plane depends on an
Agentio version that performs the replacement, so it is gated separately.

## Proposal

### Startup flags

| Flag | Default | Effect |
|------|---------|--------|
| `--e2b-enable-secrets-api` | `false` | Registers the `/secrets` routes. When unset the routes do not exist and requests return 404. |
| `--e2b-secrets-namespace` | `--system-namespace` | Namespace that holds the secret objects. It must equal EPE's `--namespace`, because EPE only reads Secrets in its own system namespace. |
| `--e2b-max-secrets` | `50` | Per-team secret count limit. Zero or negative fails startup, mirroring `--e2b-max-timeout`. It is a soft limit: the check reads the cache and creation takes no lock. |
| `--e2b-network-annotation` | `false` | Existing flag. Placeholder rules are accepted only when it is on, because only the annotation mode is read by Agentio. |

The first flag follows the `--e2b-enable-volume-api` precedent: defined in
`cmd/sandbox-manager/main.go`, threaded through `e2b.ControllerOptions`, and
checked at route registration. The two main flags are not validated against
each other at startup.

### Endpoints

Routes are registered with `registerE2BRoute`, so each endpoint exists on the
native path and on the `/kruise/api` prefix, behind `CheckBusinessReady` and
`CheckApiKey`:

| Method | Path | Behavior | Success | Failure |
|--------|------|----------|---------|---------|
| GET | `/secrets` | List, `nextToken` and `limit` (1–100, default 100). The body is an array and is `[]` when empty. | 200, `X-Next-Token` when more pages exist | 400 invalid `limit` or `nextToken`; 500 storage failure |
| POST | `/secrets` | Create | 201, `Secret` | 400 invalid name, value, metadata or body size; 409 duplicate name in the team; 403 over the count limit; 500 storage failure |
| GET | `/secrets/{secretID}` | Get one, `includePlaceholder` query parameter | 200 | 404; 500 storage failure |
| POST | `/secrets/{secretID}` | Update value or metadata; updating the value increments `currentVersion` | 200, metadata only, no `placeholder` | 400, 404; 500 storage failure or conflict retries exhausted |
| DELETE | `/secrets/{secretID}` | Delete | 204 | 404; 500 storage failure or conflict retries exhausted |

`secretID` is either the `sec_`-prefixed ID or the canonical lowercase name.
An uppercase name in the path is not lowercased and returns 404.

**Models.** The fields of the request and response models map to the E2B
OpenAPI specification as follows. The E2B project is the team here.

| Field | Request | Response | E2B counterpart | Format and validation |
|-------|---------|----------|-----------------|-----------------------|
| `secretID` | path | `Secret` | `Secret.secretID`, path parameter `secretID` | `sec_` plus the 32 hex characters of the object UID, assigned by the API server. The path also accepts the canonical lowercase name. |
| `name` | `NewSecret` | `Secret` | `NewSecret.name`, `Secret.name` | Required on create. 1–128 characters, `^[a-zA-Z0-9_-]+$`, lowercased by the server, unique within the team. A lowercased name that starts with `sec_` is rejected with 400. Cannot be changed. |
| `value` | `NewSecret`, `SecretUpdate` | never | `NewSecret.value`, `SecretUpdate.value` | Required on create. At most 16 KiB. Not returned by any endpoint. |
| `metadata` | `NewSecret`, `SecretUpdate` | `Secret` | `SecretMetadata` | Optional on write; always present in a response and `{}` when empty. At most 32 entries, keys up to 128 bytes, values up to 1024 bytes and 8192 bytes in total. On update an omitted field keeps its current value and `"metadata": {}` clears it. |
| `currentVersion` | none | `Secret` | `Secret.currentVersion` | int64. Starts at 1 and is incremented by every successful update that carries `value`, whether or not the new value differs. A metadata-only update leaves it unchanged. |
| `createdAt`, `updatedAt` | none | `Secret` | `date-time` fields of the same names | UTC, second precision. `updatedAt` is refreshed by every successful update, including a metadata-only one. |
| `randomizedPlaceholder` | `NewSecret` | `Secret` | Boolean field of the same name | Optional, default false. Cannot be changed. Every response carries the boolean on its own, `false` for a name reference; `includePlaceholder` and update responses hide only `placeholder`. |
| `placeholder` | none | `Secret` | `Secret.placeholder` | Derived from the name or the randomized placeholder, see below. Returned by create and list, by get unless `includePlaceholder=false`, and never by update. |
| `limit`, `nextToken` | list query | none | `paginationLimit`, `paginationNextToken` | `limit` is 1–100, default 100. An invalid value returns 400. |
| `includePlaceholder` | get query | none | Query parameter of the same name | Boolean, default true. An invalid value returns 400. |

**Placeholders.** Without `randomizedPlaceholder` the placeholder is
`${e2b.secrets.<name>}`. With it the placeholder is
`${e2b.secrets.v2.<random>}`, generated by the server from 32 random bytes
encoded as 43 unpadded base64url characters, and it resolves only through the
randomized form. `placeholder` is always returned by create and list, is
returned by get unless `includePlaceholder=false`, and is never returned by
update.

**Limits.** A value is limited to 16 KiB, validated on create and update.
Create and update bodies are limited to 256 KiB before decoding, which covers
the worst-case JSON escaping of a 16 KiB value and 8192 bytes of metadata.
Both overflow cases return 400.

**Status codes** follow this repository rather than E2B, so that the same
condition returns the same code across sandbox-manager endpoints: success is
200, 201 and 204; failures use only 400, 401, 403, 404, 409 and 500. 403 is
used only for the count limit. A request body that is too large returns 400,
not 413.

**Error and response hygiene.**

- Every `/secrets` response carries `Cache-Control: no-store`, including the
  401, 400, 500 and the 503 returned while the process is draining. The header
  is set by an `http.Handler` wrapped around the route outside the web
  framework, because the framework writes middleware errors without response
  headers, and outside the drain wrapper, which answers before the framework
  runs. The secrets routes are registered by their own helper,
  `registerSecretRoute`, which applies that wrapper; `registerE2BRoute` is
  unchanged.
- Access logs for `/secrets` record the route template, not the raw path, so a
  randomized placeholder mistakenly sent as `{secretID}` does not reach the
  logs. The web framework and the drain rejection log in
  `pkg/servers/e2b/activity.go` record the route template for these routes. The
  sandbox gateway access log still records raw paths; in this repository that
  route is used only by the E2E environment.
- No response, error message, log or trace contains `value`. A randomized
  placeholder is treated as a credential: it is returned only by create, list
  and get, and never appears in errors or logs. Validation errors for fields
  that may carry a secret or a placeholder report only the field path and
  index, never the input. This check runs before the existing header, address
  and regex validators, whose messages echo the input. An unsupported or
  repeated query parameter on a secrets route is reported with a fixed message
  that does not name the parameter, for the same reason.
- Errors are `web.ApiError` (`code`, `message`, `request_id`). Domain errors
  live in `pkg/sandbox-manager/errors/`; the API layer maps them to status
  codes. A storage failure returns 500 with a message that does not include
  the underlying object content.

### Ownership

The team is derived from the API key, as in every other E2B endpoint; no new
header is introduced. A secret belongs to the key's team. Admin keys and, when
authentication is disabled, every caller belong to the admin team. Secrets are
team-level: all keys of a team read and write the same secrets. Because all
teams share one namespace, isolation is enforced by filtering every operation
by team and by recording the team on each object.

### Storage

Each secret is one Kubernetes Secret object in the namespace given by
`--e2b-secrets-namespace`. Its fields map to the E2B model as follows:

| Object field or annotation | E2B counterpart | Read by | Format |
|----------------------------|-----------------|---------|--------|
| `metadata.name` | none | sandbox-manager | `e2b-secret-` followed by the first 40 hex characters of `SHA-256("<team name>/<secret name>")`. Uniqueness of the name within a team relies on Kubernetes rejecting a duplicate with `AlreadyExists`, not on a cache lookup. |
| `metadata.namespace` | none | sandbox-manager, EPE | The value of `--e2b-secrets-namespace`. |
| `metadata.uid` | `secretID` | sandbox-manager, Agentio | `sec_` plus the 32 hex characters of the UID. The UID is assigned by the API server, so a deleted and recreated secret gets a new ID. |
| `metadata.creationTimestamp` | `createdAt` | sandbox-manager | As written by the API server: UTC, second precision, `time.RFC3339`. |
| `data.apiKey` | `value` | sandbox-manager, EPE | Plaintext. The only data key, because it is the only key EPE reads. |
| `agents.kruise.io/e2b-secret-team` | Owner scope; the E2B project | sandbox-manager, Agentio | `Team.Name`; `admin` for the admin team. |
| `agents.kruise.io/e2b-secret-name` | `name` | sandbox-manager, Agentio | Canonical lowercase name. |
| `agents.kruise.io/e2b-secret-randomized-placeholder` | `randomizedPlaceholder`, `placeholder` | sandbox-manager, Agentio | The full placeholder, `${e2b.secrets.v2.<random>}`. Present only when `randomizedPlaceholder` is enabled. |
| `agents.kruise.io/e2b-secret-metadata` | `metadata` | sandbox-manager | Metadata JSON. |
| `agents.kruise.io/e2b-secret-version` | `currentVersion` | sandbox-manager | Decimal integer. |
| `agents.kruise.io/e2b-secret-updated-at` | `updatedAt` | sandbox-manager | UTC, second precision, `time.RFC3339`. |

`createdAt` and `updatedAt` use the same fixed-width layout, because the
list is sorted by string comparison of these values. A restore that
recreates the objects changes every UID and therefore every secret ID;
callers that keep an ID must list again after such a restore.

- **Reads.** All reads go through the informer-backed cache of that
  namespace. The existing cache watches Secrets only in the system namespace,
  so a non-default `--e2b-secrets-namespace` must widen the Secret informer
  scope; otherwise writes succeed and reads miss. A create response is built
  from the object just written and does not go through the cache. The cache
  shows a write only once its watch event arrives, so after a successful create
  or delete the handler polls it for up to 2 seconds until the write is
  visible; a failed cache read, or an object shown without a UID after a
  delete, is no answer and keeps the wait. A get,
  update or same-name create that the same process handles next therefore no
  longer answers 404, 409 or 403 for that write. Each replica
  has its own cache: a request served by another replica can still observe the
  state before the write. A client retries such a 404, 409 or 403 only when the
  request follows its own successful create or delete: every 100 milliseconds
  for at most 2 seconds, the same bound as the server-side wait.
- **Writes.** Update and delete look the object up in the cache, then write
  with its `resourceVersion` and retry on conflict, so each successful value
  update increments the version once. Delete passes explicit UID and
  `resourceVersion` preconditions through `client.Preconditions`. On retry the
  object is re-read by name and its UID is compared with the UID fixed at
  the first lookup; a mismatch means the secret was deleted and
  recreated under the same name, and the request is answered with 404 without
  touching the new object.
- **Count limit.** Before creating, the handler looks the name up in the
  cache and returns 409 on a hit. It then checks the count and returns 403
  when the team is at the limit, then creates the object and maps
  `AlreadyExists` to 409 as well. A same-named object that the cache of the
  serving replica has not yet observed, combined with a full team, therefore
  returns 403; across replicas this is accepted as a consequence of cache
  propagation delay.
- **RBAC.** sandbox-manager already reads Secrets cluster-wide but writes
  only `e2b-key-store` in `sandbox-system`. A new Role and RoleBinding grant
  `create`, `update`, `patch` and `delete` on Secrets in the secrets
  namespace. RBAC cannot match by name prefix, so the grant covers every
  Secret in that namespace; deployments that find this unacceptable should use
  a dedicated namespace.

Values are stored in plaintext, as API keys are in the default `secret` key
storage mode, and rely on RBAC for protection. No application-level
encryption is added.

### Data plane

**Acceptance.** Placeholder rules are accepted only when
`--e2b-network-annotation` is on. When it is off, a placeholder in the header
value of a create, clone or `PUT /sandboxes/{id}/network` request returns 400
with a message that names the flag and does not echo the placeholder. The
switch is not flipped by request content: with the flag off no component
replaces the placeholder, and whether egress is restricted then depends on
the deployment.

**Team on the Sandbox.** sandbox-manager writes a top-level `team` field into
the `agents.kruise.io/e2b-network` annotation, equal to the team annotation on
the secret objects, taken from the requesting key's team. The field is part of
`infra.SandboxNetworkConfig`, filled by the API layer and written by Infra in
`updateNetworkPolicyAnnotation`, which rewrites the whole annotation and must
therefore carry the existing `team` forward. The current Agentio ignores
unknown fields, so older versions are unaffected.

**Update semantics.** With the flag on, `PUT /sandboxes/{id}/network` keeps
the existing split in `UpdateNetworkPolicy`:

- A Sandbox that has the annotation and a `team` accepts placeholder rules.
- A Sandbox without the annotation, or with the annotation but without a
  `team` (created after the annotation mode was enabled but before this
  feature), rejects placeholder rules with 400 and suggests recreating the
  sandbox. The team is never filled in from the caller's key on update;
  ownership is written only at creation. No automatic migration is performed.
- An empty body `{}` keeps the existing rules; `{"rules": {}}` clears them.
  Neither is subject to the placeholder check.

Infra decides whether the annotation and the `team` exist and returns a
domain error; the API layer only maps it to 400.

**Validation.** The existing header validation (`translateNetworkHeaderRules`
and `ValidateHeaderAssignment`: header name charset, no `Host`, values up to
2048 bytes, no control characters) continues to apply. Placeholder validation
runs on the raw `network.rules` before same-name headers are merged, matching
E2B, so a value that a later rule overrides is still validated. The same raw
rules decide whether a request references a secret: one whose only reference
was dropped by the merge is rejected under the same conditions as a kept
reference, such as the flag being off. A request is rejected with 400 when:

- a placeholder is malformed: unclosed, nested, empty or invalid name, or a
  malformed randomized placeholder;
- one domain references more than 32 distinct secrets, counted after
  deduplication. This limit is independent of the existing limit of 16 headers
  per domain, which applies after merging;
- a header value contains an identity token placeholder
  (`${e2b.identity.tokens.*}`), which this feature does not resolve;
- the same header name carrying a randomized placeholder appears more than
  once in a domain, across transforms included;
- a placeholder appears anywhere other than a header value: domain, header
  name, `allowOut` or `denyOut`.

Validation checks format and count only; it does not check that the secret
exists, as in E2B.

Rule values cannot contain a tab character, because the existing validation
rejects every control character. E2B allows tabs in rule values. This
difference is kept as is.

**Metadata extensions.** Users can also write header values through the
`e2b.agents.kruise.io/security-rules` and
`e2b.agents.kruise.io/security-profile` metadata extensions. Agentio sends
those values as `headerManipulation` without placeholder substitution, so a
placeholder in a `headerManipulation.set` value, or in a `set` or `remove`
header name, is rejected with 400 regardless of the flags. Placeholders are
usable only through `network.rules`.

### Agentio responsibilities

The replacement itself is implemented by Agentio and is out of scope for this
repository. sandbox-manager communicates the object naming and annotation
layout defined above. For alignment, Agentio is expected to:

1. Read the `e2b-network` annotation and turn headers whose value contains a
   placeholder into a token transformation.
2. Read secrets from EPE's system namespace by team and placeholder. An
   annotation with placeholder rules but no `team` must not fall back to any
   team, including admin.
3. Apply a randomized placeholder only to requests that carry the same header
   with the same value, after trimming spaces and tabs from both sides;
   other requests have the header removed.
4. Never forward placeholder text to the destination on the egress paths it
   inspects, including when the rule fails to load, EPE is unavailable or the
   secret does not exist. Whether the request is blocked or the header is
   removed is left to Agentio.

How a missing secret, multiple placeholders in one value, or an invalid
replacement result are handled is decided by Agentio following E2B semantics.

## Security

- The `e2b-network` annotation is a credential grant: whichever team it
  names, Agentio uses that team's secrets. Deployments that enable this
  feature must not bind roles that allow creating or editing Sandbox objects
  directly, such as `sandbox-editor-role`, to tenants. A deployment that does
  need tenant write access requires a separate ownership check, for example
  an admission webhook, which is out of scope.
- With API key authentication disabled, every caller is treated as the admin
  team and shares one set of secrets. This mode suits a trusted single-tenant
  environment only. Disabling `--e2b-enable-secrets-api` does not disable the
  data plane; a sandbox can still reference existing secrets.
- A randomized placeholder is stored as part of the rule text in the
  `e2b-network` annotation, so anyone who can read Sandbox objects can see
  it. This is an accepted boundary of the annotation-based data plane.
- Secret values are never logged. Access logs for `/secrets` use the route
  template so that a placeholder sent in the path is not recorded.

## Compatibility

The endpoints and models follow the E2B OpenAPI specification
(Python SDK 2.68.0). Observable differences:

| Area | E2B | This repository | Reason |
|------|-----|-----------------|--------|
| Body too large | 413 | 400 | E2B business endpoints here do not use 413. |
| Over the count limit | 409 | 403 | Matches `ErrorQuotaExceeded` handling for sandbox creation. |
| Delete a missing secret | 204 | 404 | Matches volume deletion. |
| `Idempotency-Key` | Supported | Ignored; a retried create is a normal create | Not implemented. |
| Update without `value` | Rejected | Allowed when `metadata` is present | Repository extension. |
| Invalid `limit` or `nextToken` | Rejected before the handler | 400 | Code not documented publicly by E2B. |
| Tab in a rule value | Allowed | Rejected | Existing header validation. |
| `error_code` in errors | Present | Absent | Errors use `web.ApiError`. |

## Upgrade Strategy

- **Enabling.** Upgrade Agentio to a version that replaces placeholders and
  retire its old instances before turning on `--e2b-network-annotation` for
  placeholder use. Before the first enablement, inspect the `e2b-network`,
  `security-rules` and `security-profile` annotations of existing Sandboxes
  for placeholder text in header-writing rules: older sandbox-manager versions
  wrote such text verbatim and Agentio sent it verbatim, and the new Agentio
  changes the behavior of those rules.
- **Upgrading sandbox-manager with the annotation mode already on.** Upgrade
  Agentio first. During the sandbox-manager rollout, pause sandbox creation,
  clone and network update requests on both route sets, or move that write
  traffic to new instances in one step, and wait for in-flight writes on old
  instances. Accept placeholder rules only after every instance that receives
  traffic runs the new version: an old instance rewrites the annotation on a
  `{}` network update and drops the `team` field, and its create and clone
  paths have no placeholder validation.
- **Disabling.** Turning off `--e2b-network-annotation` rejects every
  placeholder rule on write. It disables the whole annotation mode, not only
  secrets: new Sandboxes use the TrafficPolicy backend again, and settings it
  rejects, such as wildcard `allowOut`, fail. Before rolling Agentio back,
  stop all writers, let in-flight writes finish and clean placeholder rules
  from the three annotations. An owner can clean its own Sandbox through the
  network update endpoint only when it holds the full network configuration
  and the placeholders are all in `e2b-network`; otherwise an operator edits
  the annotation, removing transforms and domain entries left empty, since
  Agentio refuses to load an empty transform. Rolling Agentio back while
  keeping the new sandbox-manager with the flag off is sufficient, because
  that version rejects placeholder rules.
- **Team retirement.** Secrets are owned by team name and are not removed
  when the team's last API key or its namespace is deleted. Before a team
  name is reused for another tenant, an operator revokes every key of the
  team, confirms each sandbox-manager replica rejects the old keys, deletes
  the team's secret objects and waits for every replica's cache and EPE to
  stop resolving them.

## Alternatives

- **Store secrets in MySQL** through the existing `--e2b-key-storage=mysql`
  DSN. The key store keeps only HMAC digests because keys are compared, never
  returned, while a secret value must be recovered in plaintext for the
  header. This would require application-level encryption and master key
  management, plus a new EPE endpoint with cache invalidation. Kubernetes
  Secret needs none of that because EPE already watches Secrets in its system
  namespace.
- **A dedicated secrets store service.** More components to deploy and
  operate for a per-team limit of tens of objects.
- **Translate rules into `headerManipulation` or `tokenTransformation` in
  sandbox-manager.** The translation depends on runtime state and failure
  handling that belong to the egress component. Recording the raw rules keeps
  sandbox-manager backend-neutral and leaves the translation to Agentio.
- **`generateName: e2b-secret` for the object name.** It makes object names
  unique, but not the pair of team and name that the E2B model requires: two
  concurrent creates of the same name would both pass the cache check and
  both succeed. The deterministic name turns `AlreadyExists` into an atomic
  duplicate check and lets a conflicted write re-read the object by name.
- **Change the CRD.** Not needed: the annotation already carries the raw E2B
  rules and tolerates the added `team` field.
- **Accept placeholders whenever they appear, regardless of the flag.** With
  the flag off nothing replaces them, and whether egress is restricted would
  then depend on request content rather than on an operator decision.

## Test Plan

**Unit tests** (table-driven, in the existing test files):

- Name normalization, the reserved `sec_` prefix, metadata limits, oversized
  value and body.
- Randomized placeholder format and uniqueness across secrets.
- 409 on a duplicate name, 403 over the limit, the same name allowed in
  different teams, and the 409/403 order relative to cache visibility.
- No `value` in any response, no `placeholder` in update responses, no
  placeholder text in validation errors.
- The response contract of `randomizedPlaceholder`: a boolean on every
  response, also with `includePlaceholder=false` and on update, with the
  reference in `placeholder` only. The E2B SDK falls back to the name
  reference in `Secret.fill` only when the field is `false`; an omitted field
  makes it throw.
- Query errors on the secrets routes do not name the query parameter.
- Data plane: a request whose only secret reference was dropped by the
  same-name merge is rejected like one that keeps the reference.
- `Cache-Control: no-store` on success, 401, 400, 500 and the draining 503, on
  both route sets; access logs contain the route template only.
- Storage: object name, annotations, `apiKey` key, namespace, `secretID`
  derived from the UID, fixed-width time format, concurrent same-name
  creation, conflict retry with a single version increment, and delete or
  update of a same-name recreated object returning 404 while leaving the new
  object untouched; a create and a delete do not return before the cache
  shows them, a failed cache read does not end that wait, and a canceled
  request keeps the successful write. The
  controller-runtime fake client does not populate `metadata.uid` or
  `metadata.creationTimestamp` on create, so these tests set both through an
  interceptor.
- Cache scope: with the default namespace the Secret informer still watches
  only the system namespace; with a non-default `--e2b-secrets-namespace` it
  watches both.
- Data plane: `team` written and preserved on update; 400 for placeholders
  when the flag is off, when the annotation or `team` is missing, in metadata
  extensions, outside header values, with identity token placeholders, with
  duplicate randomized header names, and with more than 32 distinct
  references; `{}` and `{"rules": {}}` update semantics unchanged.
- `--e2b-max-secrets` of zero or a negative value fails startup.

**E2E** (HTTP calls on a kind cluster, following `test/e2b/test_volumes.py`):
the five endpoints against the table above, the Secret objects in the
namespace, the team-wide count limit, and the `e2b-network` annotation of a
sandbox created with a placeholder rule. The `E2E for E2B Secrets API`
workflow runs it with `--e2b-enable-secrets-api`, `--e2b-network-annotation`
and `--e2b-max-secrets=3`; in any other deployment the cases are skipped
unless `SECRETS_E2E=true`, which turns that skip into a failure. The count
limit case also fails in that mode when the limit is not 3, so a workflow run
cannot pass without having exercised the limit.

**Integration with Agentio** (skipped when Agentio is not deployed): a
request from inside the sandbox carries the secret value at the destination;
when substitution cannot complete (secret deleted, rule load failure, EPE
unavailable) the destination receives no placeholder text; randomized
placeholders are applied only to requests that carry the matching header; a
recreated secret's old randomized placeholder no longer resolves.

## Implementation History

- [ ] 12/21/2026: Proposed idea
- [ ] 12/21/2026: Open proposal PR
