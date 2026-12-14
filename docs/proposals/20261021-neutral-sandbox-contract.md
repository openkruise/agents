# Neutral Sandbox contract

## Declarative Claim and Clone

For template and checkpoint creation, E2B sends the requested metadata, lifecycle,
runtime, mounts and network configuration through Manager. OpenKruise
claim options carry image and resource overrides alongside pool fallback
and security profiles. Manager supplies quota admission and, when enabled, a
short ID generator. Neither callback receives a candidate Sandbox.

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

## Sandbox lifecycle states

The SandboxSet controller, sandbox-manager and gateway share the state values
in `pkg/sandboxstate`. Go callers using `api/v1alpha1.SandboxStateRunning`
and its siblings migrate to `sandboxstate.Running` and the corresponding
constants. Kubernetes CRD phases and serialized API fields keep their names.

`utils.GetSandboxState` derives the state and a diagnostic reason from one
Sandbox observation. A claimed running instance that is still getting ready
reports `provisioning`. An instance past its shutdown deadline reports
`expired`. Deleted, succeeded, failed and terminating instances report
`dead`. The other states are `creating`, `available`, `running` and
`paused`. A caller that needs the Kubernetes Pending phase reads that phase
directly. Backend reasons are for diagnostics.

SandboxSet groups provisioning instances with used instances. Expired and
dead instances enter the reclamation group. The active count used to refill
claim replicas counts creating, available, running and paused instances.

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

The Manager authorizes the refresh and passes the original Sandbox handle to
Infra. OpenKruise repeats the scoped public ID lookup before and after calling
the issuer. Each observation must match the authorized instance's namespace,
name, UID and public ID and pass the Manager's owner, lifecycle and traffic JWT
checks.

The post-issuance observation and validation have a two-second deadline. The
refresh also fails if the caller's issuance context ends or the token expires
during that check. An ambiguous public ID found during either check follows the
lookup fault mapping above. Concurrent refreshes share an issuance when they
carry the same namespace scope, public ID and user.

## System Kubernetes dependencies

Sandbox-manager assembles API-key storage, team namespace validation and short
ID Lease allocation in `SystemKubernetes`. The Sandbox backend owns access to
its resources, such as Sandbox CRs and Pods for sandboxcr. With sandboxcr, the
system dependencies and the backend share one controller-runtime manager,
whose lifecycle is owned by the Sandbox cache. A custom backend can own its
own client and cache. When sandbox-manager is configured with Kubernetes, it
starts a separate system cache for the system namespace and cluster-scoped
resources. This cache can start without the Sandbox CRDs.

API-key Secret bootstrap uses the system API reader before the cache starts.
Once the key storage starts, reload confirmation uses the system cache.
Team validation uses a cached Namespace read for either authentication
storage mode. The Manager's primary election keeps its own Kubernetes client.
Worker ID allocation retains its live Lease reads and writes.

The separate cache has 30 seconds to register and initially sync the required
informers before startup continues. With authentication enabled, it syncs
Namespaces and, in Secret storage mode, Secrets in the system
namespace. A startup failure is returned to the caller. An unexpected cache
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

Sandboxes controlled by a SandboxTemplate Version still publish the template
build route for authenticated context uploads. They stay outside service lists
and quota accounting.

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
ordering. The OpenKruise projection in `pkg/controller/sandbox/route` is
shared by the native controller, the CR-backed Sandbox infrastructure,
Gateway and SessionService. It shares native lifecycle and traffic field
readers with other Sandbox callers through `pkg/sandboxobservation`. The
projection's dependencies exclude caches, Controller reconciliation, feature
gates and Manager. Manager subscribes to route events and reads the projected
routes through the Infra contract.
