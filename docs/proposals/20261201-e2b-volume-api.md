---
title: Opt-in E2B Volume API and Volume Connect
authors:
  - "@TBD"
reviewers:
  - "@TBD"
creation-date: 2026-12-01
last-updated: 2026-12-01
status: provisional
---

# Opt-in E2B Volume API and Volume Connect

| Metadata | Details |
|----------|---------|
| **Status** | Provisional |
| **Created** | 2026-12-01 |
| **Related Components** | sandbox-manager |

## Summary

This proposal restores the E2B-compatible volume management endpoints
(`/volumes`) in sandbox-manager behind a startup flag, adds a custom
`POST /volumes/connect` endpoint that resolves an existing PersistentVolume
into an E2B volume reference, and defines how the sandbox creation request
merges the native `volumeMounts` field with the
`e2b.agents.kruise.io/csi-volume-config` metadata extension.

## Motivation

The volume endpoints were implemented but temporarily disabled at route
registration. Deployments that do not use managed volumes should not expose
them, while deployments that do need a supported way to reference
pre-provisioned PVs (for example an existing NAS or OSS PV) without creating
a PVC through the API.

## Proposal

### Startup flag

`--e2b-enable-volume-api` (default `false`) on sandbox-manager. When unset,
no `/volumes` route is registered and requests return 404. The flag threads
through `e2b.ControllerOptions.EnableVolumeAPI`.

### Endpoints

When enabled, the following routes are registered on both the native path
and the `/kruise/api` customized prefix, guarded by `CheckBusinessReady` and
`CheckApiKey`:

| Method | Path | Behavior |
|--------|------|----------|
| POST | `/volumes` | Create a PVC and wait for PV binding (existing handler). |
| GET | `/volumes` | List the caller's volumes (existing handler). |
| GET | `/volumes/{volumeID}` | Get a volume by PV name; resolves the display name via the PVC volume-name index. |
| DELETE | `/volumes/{volumeID}` | Delete the PVC resolved through the volume-name index. |
| POST | `/volumes/connect` | New: resolve an existing PVC-created volume by PV name. |

The CRUD paths and the `Volume {volumeID, name}` model match the upstream
E2B OpenAPI specification. `connect` is a kruise custom extension; upstream
has no equivalent. The model additionally carries a `token` field reserved
for a volume access credential; it is always empty for now.

All volume operations, including the storage-class reads used by create
validation, are reached through `SandboxManager` delegates
(API → Manager → Infra); the API layer holds no direct Infra reference.

The `x-e2b-kruise-volume-storage-class` create header is optional. When
omitted, the request resolves the default StorageClass marked with the
`e2b.agents.kruise.io/default-storage-class: "true"` annotation; with several
marked classes the most recently created wins. The Kubernetes
`storageclass.kubernetes.io/is-default-class` annotation is deliberately not
consulted, so the volume default is independent of the cluster's PVC
defaulting. No marked class fails the request with `400`. A failed
StorageClass read (Get or List backend error) is a server-side failure and
maps to `500`, not `400`. The resolved class
is written back into the request and subject to the same
WaitForFirstConsumer rejection as an explicit class.

Two StorageClass annotations supply defaults for omitted create headers:
`e2b.agents.kruise.io/default-volume-size` (a positive Kubernetes quantity)
and `e2b.agents.kruise.io/default-volume-access-mode`. They apply only when
the corresponding header is absent; explicit header values always win, and
an explicit zero or negative size header is rejected at parsing. With
neither header nor annotation the request fails with `400`, as does an
invalid annotation value. Defaults are resolved from the effective storage
class, including one resolved through the default-storage-class annotation.

### Get by PV name

All volume operations only consider PVC-created volumes: a PV without a
bound PVC is not a volume. Both PVC field indexes (owner and volume name)
only contain claims whose `status.phase` is `Bound`, so a pending claim is
neither listed nor resolvable. `GET /volumes/{volumeID}` lists
PersistentVolumeClaims in the caller's namespace through the informer-backed
`volumeName` index (`spec.volumeName` equal to the volumeID). The returned
`volumeID` is the PV name and the returned `name` is the PVC name. A volumeID
with no bound PVC in the caller's namespace returns `404`, whether the PV is
missing, unbound, or its PVC lives in another namespace. The PVC's
`spec.volumeName` is the authoritative binding, so a same-named PVC recreated
after the original was deleted resolves as the current binder of the PV; no
PV claimRef inspection is involved. If more than one bound PVC in the
caller's namespace claims the same PV, the binding is ambiguous and the
lookup fails with an internal error rather than picking an arbitrary claim.

Ownership is enforced inside Infra's `GetVolume`, which takes the caller's
user ID with the lookup: after resolving the PVC through the volume-name
index, a PVC owned by someone else yields a nil result with no error and the
denial is logged; the API layer maps that to `404`, identical to a missing
volume, preventing enumeration. A PVC without an owner annotation is
considered unowned and readable/connectable by any authenticated caller;
deletion is stricter (see below).

`DELETE /volumes/{volumeID}` resolves the PVC through the same helper and
deletes it, so get, connect, ownership, and delete all agree on which
object a volumeID refers to. Deletion requires an explicit owner match on
the resolved PVC: a foreign or absent owner is denied and answered with
the same `404` as a missing volume, so pre-existing unowned claims cannot
be removed through the API (with a `Delete` reclaim policy that would
destroy the backing volume and its data). The delete carries UID and
resourceVersion preconditions so a claim replaced or updated since the
lookup aborts the delete instead of removing someone else's replacement.

### Volume connect

Request body: `{"name": "<pvName>"}`. The handler validates the name as a
DNS-1123 subdomain and resolves the volume through Infra's `GetVolume`
(informer-backed PVC volume-name index lookup), sharing the same resolution
as `GET /volumes/{volumeID}`. It is a pure lookup: no resource is created,
modified, or ownership-claimed. `GetVolume` itself enforces the ownership
rule: a foreign-owned volume returns the identical `404` as a
missing one, so connect discloses neither its existence nor its bound PVC
name. On success it returns `200` with
`Volume{volumeID: pvName, name: <bound PVC name>}`; a PV without a bound
PVC returns `404`, as does a missing PV.

The returned volume name can be used as `volumeMounts[].name` in sandbox
creation only for API-created volumes owned by the caller; unowned volumes
pass connect but their names are not resolvable at creation, because the
owner-indexed volume list excludes them. Mounting goes through the existing
CSI mount path. `connect` does not inspect the PV phase; whether the volume
can actually be mounted is decided by the CSI mount flow at sandbox creation.

Known limitation of the existing CSI mount path: it fabricates the CSI
volume ID from the PV name plus a random suffix instead of sending
`spec.csi.volumeHandle`, so lookup-driven drivers (e.g. csi-driver-host-path)
cannot resolve dynamically provisioned volumes. Attribute-driven drivers
(NAS/OSS/NFS) mount from volume attributes and are unaffected. A TODO in the
mount provider tracks switching to the volume handle per driver; this
proposal does not change that behavior.

### volumeMounts and csi-volume-config merge

Sandbox creation accepts both the native `volumeMounts` field
(`[{name, path}]`) and the `e2b.agents.kruise.io/csi-volume-config` metadata
extension (a JSON array of `CSIMountConfig`). Previously the metadata
overwrote the converted `volumeMounts` wholesale.

`volumeMounts[].name` is the volume **name**, while CSI mount configs
require the volume **ID** (the underlying PV name). The merge resolves each
referenced volume name to its volume ID through the caller's PVC-created
volume list, which only contains `Bound` PVCs. An unknown name — including
a PVC that is not yet bound — fails the request with `400` ("not found").
The resolution is unconditional: it applies whether or not
`--e2b-enable-volume-api` is enabled (see Compatibility).
The merged contract is:

1. Metadata extensions are parsed first into CSI mount configs.
2. A metadata config without `pvName` borrows the resolved volume ID of the
   `volumeMounts` entry on the same `mountPath`, keeping the metadata's
   richer fields. When no `volumeMounts` entry exists on that path, the
   request fails with `400` instead of leaving `pvName` empty.
3. Each remaining `volumeMounts` entry whose `path` is not already
   configured is appended as
   `CSIMountConfig{pvName: <resolved volume ID>, mountPath: path}`.
4. On identical `mountPath` with both names present, the metadata config
   wins: it may carry richer fields (`subPath`, `readOnly`) that the native
   field cannot express.

The merged list feeds the existing claim/clone CSI mount flow and is
persisted to the `csi-volume-config` annotation, so resume and re-mount
reuse the same configuration.

## Security

`connect` performs no writes and grants no ownership; mounting a PV still
goes through the existing CSI mount path, whose authorization model is
unchanged. Like the get/delete endpoints, `connect` enforces the ownership
rule and answers foreign-owned volumes with the same `404` as missing ones,
so it cannot be used to probe other users' volumes. All volume endpoints
require API-key authentication when authentication is enabled.

The `{volumeID}` middleware and the `GET`/`connect` handlers authorize
through the same owner-aware `GetVolume` lookup, and `DELETE` resolves the
bound PVC through the same volume-name index helper in the caller's
namespace, so the authorized object and the deleted object are always the
same PVC. A PV without a matching PVC in the caller's namespace is rejected
with `404` before any deletion.

## Compatibility

The flag gates only the `/volumes` routes and the PV/StorageClass informer
pre-warm. It defaults to `false`, so deployments that do not opt in expose
no volume endpoints and keep their existing informer set and RBAC surface.

**Breaking change on the create path.** `volumeMounts[].name` previously
passed through verbatim as a PV name, letting callers mount any
pre-provisioned PV directly. It now always means the volume name (the
bound PVC name) and is resolved through the caller's own bound volumes,
regardless of the flag. A raw PV name that is not one of the caller's bound
volumes is rejected with `400`, and a name that is both a PV name and a PVC
name bound to a different PV now mounts the PVC's bound PV. This aligns
`volumeMounts` with the upstream E2B volume-name semantics; there is no
legacy pass-through mode.

**Migration.** Callers that mount pre-provisioned PVs by name should move
those mounts to the `e2b.agents.kruise.io/csi-volume-config` metadata
extension, which still accepts raw `pvName` values unchanged. Requests that
supply both inputs get the merge semantics above.

`GET` and `DELETE /volumes/{volumeID}` resolve the PVC by the
volume-name index scoped to the caller's namespace; both require a bound
PVC, so a PV without a matching PVC returns `404` on both. `GET /volumes`
(list) keeps the PVC owner-index lookup.

## Test Plan

- Unit tests for `ConnectVolume` (auth, body/name validation, not-found,
  success) and route gating on both prefixes.
- Table tests for storage-class resolution: an empty header resolves the
  default class (most recent when several are default, with the newest
  class sorting between older ones by name), a missing or
  WaitForFirstConsumer default fails with `400`, an explicit class
  bypasses the default, and injected Get/List backend failures fail with
  `500`.
- Table tests for storage-class default annotations: omitted size and access
  mode are filled from the annotations, explicit headers win, invalid or
  non-positive annotation values fail with `400`, and omitted fields without
  annotations keep the existing required-field errors.
- Table tests for the merge semantics: volume names resolve to volume IDs,
  distinct paths merge, identical `mountPath` keeps the metadata config, a
  metadata config without `pvName` borrows the resolved volume ID on the
  same path, and unknown names, PVs without a PVC, unbound PVCs, and a
  metadata config without `pvName` and no matching mount return `400`.
  A parse test asserts that `volumeMounts` reach the merge unconverted.
- Table tests for the index-based get with owner enforcement: owned volume
  resolves for its owner, foreign-owned volume yields a nil result without
  error, PVC outside the caller's namespace, PV without a bound PVC,
  recreated same-named PVC resolving as the current binder, multiple bound
  PVCs for one PV failing as ambiguous, missing volume, and unowned-PVC
  access through the API-key middleware.
- Delete tests: owner delete succeeds; foreign-owned, empty-user, and
  unowned deletes are denied and leave the PVC intact; and a claim
  replaced between lookup and delete survives the precondition-guarded
  delete.
- Cache startup tests assert the pre-warmed informer set per flag mode:
  Pod only when the volume API is disabled, Pod plus PV and StorageClass
  when enabled.
- E2E suite `test/e2b/test_volumes.py` (workflow `e2e-e2b-volume.yaml`,
  kind + csi-driver-host-path, manager deployed with
  `--e2b-enable-volume-api`): create/list/get/connect/delete lifecycle with
  PVC/PV state assertions, create-validation `400`s, default-storage-class
  resolution, storage-class annotation defaults, not-found semantics,
  unowned-PVC connect with delete denial, cross-user `404` isolation, and
  flag gating by toggling the deployment argument at runtime. Under `VOLUME_E2E=true` a
  disabled API or a missing hostpath StorageClass fails the suite instead of
  skipping, the declared fixture classes are pinned to their manifest values
  (default marker, Immediate binding, `2Gi` / `ReadOnlyMany` annotations),
  and the default-class and annotation tests must exercise their success
  paths, so the dedicated workflow cannot pass green with the feature
  absent or degraded. No sandbox is created and no volume is mounted.
