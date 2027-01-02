# Neutral Sandbox contract

## Declarative Sandbox creation

E2B removes one trailing `:default` from `templateID` and calls
`CreateSandbox` with a single `Source`. Manager passes that value and
the caller's `Namespace` to Infra, together with the requested metadata,
lifecycle, runtime, mounts and network configuration. Manager supplies
quota admission, credentials and, when enabled, a short ID generator.
Neither callback receives a candidate Sandbox.

`Namespace` names the resource scope within the selected backend. E2B
derives it from the caller's Team. OpenKruise uses the Kubernetes namespace.

Each backend resolves the source and chooses how to deliver the instance.
OpenKruise checks [Builds](20260916-sandbox-template-build-and-e2b-compatibility.md#instance-creation)
first. Only a miss allows the parallel SandboxSet and snapshot lookups.
The first match wins. Claim handles pool delivery and static Builds.
Clone handles captured Builds and user snapshots. The backend checks
naming and in-place overrides before attempting delivery.

The OpenKruise adapter resolves CSI requests and storage authorization
metadata once before entering the retry loop. It translates the request into native
options and applies the final ID, deadlines and metadata to each candidate
before the pool update or cold create. Storage providers must emit only
public metadata. The usual metadata and list filters apply to storage-auth
and custom provider keys. E2B rejects user annotations and labels named
`security.agents.kruise.io/storage-auth` or `security.agents.kruise.io/token-status`.
Native SandboxClaim still accepts these annotations on the Sandbox but
omits them when copying claim annotations to the Pod template.

Clone restores the checkpoint security settings and mounts unless an
explicit JWT setting or a new mount configuration overrides them. A new
mount's authorization metadata overrides the restored value for the same
key. The clone receives a fresh runtime access token. The
existing retry rules for exact names and ambiguous creates still apply.

## Sandbox views and operations

E2B authenticates the API key without looking up a Sandbox or volume.
Manager supplies the authenticated user and namespace scope. Infra applies
both filters to single and list queries. A single lookup checks the final
owner after any refresh and returns `ErrSandboxNotFound` for a mismatch.
On an informer miss, OpenKruise waits for propagation only when a regular
delivery route matches the caller's scope and owner. A cached Sandbox needs
no local route. Missing and foreign Sandboxes have identical 404 responses. Deleting either
returns 204 without deleting a resource, withdrawing a route or releasing quota.

Manager returns a `SandboxView` for each authorized Sandbox. Its `Info()`
method returns a copy of one observation. `Credentials()` reads the runtime
and traffic credentials from that observation without issuing tokens.
The API passes the view back to the same Manager for lifecycle operations.
Resume and timeout updates return a new view.

Creation succeeds only after the backend has installed the network policy.
OpenKruise records Claim and Clone metrics and annotates the Manager span.
If legacy policy installation fails, it deletes the bound instance outside
the retry loop and returns the resource location and cleanup outcome with
the error. Only an accepted deletion permits release of the original
reservation. Existing route events withdraw the route. This internal cleanup
does not count as a Manager delete request or start a Manager delete span.
Explicit deletion retains proactive route withdrawal and peer sync.

For E2B List, the API maps protocol states to internal states and passes the
query criteria to Manager. The backend checks for conflicting public IDs in
the requested scope before Manager filters and paginates the candidates.
Pagination uses the original claim-time key and the public ID as a tiebreaker.
Manager builds full observations only for the requested page and does not
read credentials when listing. OpenKruise matches annotations only, treating
a missing annotation as an empty value. The response includes public labels
with annotations taking precedence.

`SandboxInfo.Metadata` carries the backend's public, user-visible key/value
data for one observation, with internal keys omitted and no protocol wire
fields. API layers map it to their response models and add protocol-specific
entries.
For the OpenKruise backend, public labels and annotations are merged with
annotations taking precedence. The E2B List metadata filter remains a separate
backend compatibility rule over persisted annotations only; it is not
evaluated against the merged response metadata.

OpenKruise checks the original UID and the operation's preconditions when
retrying a write. A timeout update cannot overwrite a concurrent pause's
retention deadline. Snapshot creation requires a running Sandbox at lookup.
If a pause races with the snapshot, Manager reports success only after the
Checkpoint succeeds and provides a snapshot ID.

## Sandbox lifecycle states

The SandboxSet controller, sandbox-manager and gateway share the state values
in `pkg/sandboxstate`. Go callers using `api/v1alpha1.SandboxStateRunning`
and its siblings migrate to `sandboxstate.Running` and the corresponding
constants. Kubernetes CRD phases and serialized API fields keep their names.

`utils.GetSandboxState` derives the state and a diagnostic reason from one
Sandbox observation. A claimed running instance that is still getting ready
reports `provisioning`. A claimed instance in the Upgrading phase reports
`provisioning` when `spec.paused` is false, and `paused` when it is true.
An instance past its shutdown deadline reports `expired`. Deleted,
succeeded, failed and terminating instances report `dead`. The other states
are `creating`, `available`, `running` and `paused`. A caller that needs the
Kubernetes Pending phase reads that phase directly. Backend reasons are for
diagnostics.

SandboxSet groups provisioning instances with used instances. Expired and
dead instances enter the reclamation group. The active count used to refill
claim replicas counts creating, available, running and paused instances.
An upgrading instance also counts.

E2B List, Describe and Delete admit running, paused and provisioning
instances. List and Describe present provisioning instances as running.
List omits other states and Describe returns 404 for them. Owners can
also delete an expired instance. Once deletion is accepted, the manager
removes its route and requests quota release. Expiry alone leaves the
instance counted until deletion or termination is observed. Delete returns
204 for an absent instance or one outside the deletable states.
Manual Pause returns 409 if
the instance is marked for deletion or its shutdown deadline has passed,
even when it is still running and ready. Such a request cannot extend
the instance's retention. Traffic forwarding requires a running
instance with an address. The existing route refresh protocol retains its
deletion markers.

A trusted lookup that detects conflicting instances under one public ID fails
as a backend identity fault, preserving its cause and returning no candidate.
Manager propagates an internal fault and the API maps it to 500; ordinary misses
and ownership hiding retain their existing mappings. This does not add global
conflict scanning or recovery. The follow-up shared-state implementation owns
source validation, ordering, delete fences and general duplicate-ID protection.

## Traffic token refresh

The initial Sandbox lookup for a token refresh now has the same two-second
limit as an ordinary lookup. Previously it could wait for the caller's full
deadline. This bounds the wait when a route is present but the informer
never observes the Sandbox. An earlier caller deadline still applies.
If the lookup times out, the API returns 500 and issuance never starts.

The Manager authorizes each refresh and calls the bound Sandbox handle.
OpenKruise repeats the scoped public ID lookup before and after calling
the issuer. Each observation must match the authorized instance's namespace,
name, UID and public ID and pass the Manager's owner, lifecycle and traffic JWT
checks.

The post-issuance observation and validation have a two-second deadline. The
refresh also fails if the caller's issuance context ends or the token expires
during that check. An ambiguous public ID found during either check follows the
lookup fault mapping above. Within one backend, concurrent refreshes for the
same scope, public ID and user share one issuance. The backend checks the
original instance for that issuance. Waiters rely on public ID uniqueness.

## Network policy

Updates require a running or paused Sandbox and use the network mode
recorded at delivery. Omitted header rules
preserve existing assignments. An empty set clears them. In TrafficPolicy
mode, the backend applies header changes before widening destination access.
It verifies ownership and uses UID and resource version preconditions when
updating or deleting policies. Manager captures the view after installation
so the response and route reflect the same observation.

## Storage

The volume API remains opt-in. With either setting the API resolves mount
names in the caller's scope for both create and clone. Explicit CSI settings
win on a shared path and can use the resolved ID when the PV name is absent.
Volume creation takes `ByteSize` in whole bytes. Zero requests the backend
default. OpenKruise resolves the storage class and validates the effective
settings inside `CreateVolume`. It owns storage authorization, binding and
CSI requests. Deletion requires an explicit owner match and uses the observed
claim UID and version. Volume reads and deletes return 404 for a missing
volume or a different owner. Unowned volumes remain readable.

## Backend access

Manager keeps its Infra instance private. Neither the service API nor the
neutral Infra contract exposes a backend cache. Code review checks that
`GetInfra` and `GetCache` stay out of those interfaces. Only the OpenKruise
backend, the independent controller and `pkg/sandbox-gateway/wake` may import
`pkg/lifecycle/claim`, including in tests. Gateway wake reuses
`claim.RefreshFromInformer` to reject replacements and retain a newer
observation.

OpenKruise records the control plane at the creation entry point. Manager
claims and clones use the `e2b` label. Independent SandboxClaim operations
keep the `k8s` label. The neutral creation request carries no such label.

Templates, instance views, admission and quota observations share the
resource units defined in `pkg/sandboxresource`. Depguard keeps Kubernetes
imports out of that root package. OpenKruise uses
`ResourceUnits` from `pkg/sandboxresource/podresource` to read each regular
container's requests and limits in millicores and bytes. Claim and clone pass the final units
to the same admission callback after resource overrides and before persistence.
E2B keeps separate template and instance display rules. Quota admission and
reconciliation both sum CPU limits and round each memory limit up to MiB
before summing.

Public Sandbox IDs must be globally unique, immutable and never reused.
The standard short ID generator assigns a fresh ID at each delivery.
The legacy OpenKruise `namespace--name` format repeats an ID when a name
is reused in the same namespace. Operators retaining that format for
compatibility accept the risk that an old ID can address a new instance.

## System Kubernetes dependencies

Sandbox-manager assembles API-key storage and short ID Lease allocation in
`SystemKubernetes`. The Sandbox backend owns access to
its resources, such as Sandbox CRs and Pods for sandboxcr. With sandboxcr, the
system dependencies and the backend share one controller-runtime manager,
whose lifecycle is owned by the Sandbox cache. A custom backend can own its
own client and cache. When sandbox-manager is configured with Kubernetes, it
starts a separate system cache for the system namespace and cluster-scoped
resources. This cache can start without the Sandbox CRDs.

API-key Secret bootstrap uses the system API reader before the cache starts.
Once the key storage starts, reload confirmation uses the system cache.
Before issuing a key for a non-admin team, Manager checks that the team's
namespace exists through the OpenKruise backend cache. A missing namespace
or a failed lookup prevents issuance in both key storage modes.
The Manager's primary election keeps its own Kubernetes client.
Worker ID allocation retains its live Lease reads and writes.

The separate cache has 30 seconds to register and initially sync the required
informers before startup continues. In Secret storage mode, it syncs Secrets
in the system namespace. A startup failure is returned to the caller. An unexpected cache
exit after the startup check terminates the process, as for the shared
controller manager.

## Service visibility during a rolling upgrade

Service queries, route publishers and quota observations include OpenKruise
Sandboxes marked as delivered. Native Checkpoint claims set the claimed label
at creation and record the claim timestamp after runtime initialization and
mounts. Their replicas become visible when that timestamp is persisted. A
Sandbox retained after failure can withdraw an older route using its resource
key and version, even when it lacks the delivery mark. SessionService uses
its own verified member lookup for the runtime credential. If the bound
member is gone or no longer eligible, Gateway returns
`502 BoundSandboxUnavailable` and preserves the session binding. Service
unavailability or a failed backend read returns `503 SessionManagerUnavailable`.

Sandboxes controlled by a SandboxTemplate Version use ordinary routes and
stay outside service lists and quota accounting. Gateway identifies context
uploads on the runtime port and applies the template upload token check and
multipart conversion.

The OpenKruise adapter projects delivered observations into the existing
`sandboxroute.Route` model before publishing them to Manager. Manager wires the
route source separately from the Sandbox business interfaces. Peer refresh
continues to use the existing route format and deletion watermarks.
Traffic-triggered wake checks delivery before resuming and again before
projecting the refreshed route.

Upgrade the Controller first, then Manager and Gateway. Once the last old
route publisher has stopped and its in-flight peer refresh requests have
drained, roll any Manager and Gateway receivers that ran during the overlap
to rebuild their in-memory routes. Wait for initial informer synchronization
before verifying visibility. Active entries do not expire when the deletion
fence retention period elapses.

## Legacy route projection

The shared `pkg/sandboxroute` package owns route values, validation and
ordering. The OpenKruise projection in `pkg/sandboxroute/projection` is
shared by the native controller, the CR-backed Sandbox infrastructure,
Gateway and SessionService. It shares native lifecycle and traffic field
readers with other Sandbox callers through `pkg/sandboxobservation`. The
projection's dependencies exclude caches, Controller reconciliation, feature
gates and Manager. Manager subscribes to route events and reads the projected
routes through the Infra contract.
