---
title: Independent Custom FUSE Runtime Injection
authors:
  - "@AlbeeSo"
reviewers:
  - "@TBD"
creation-date: 2026-12-03
last-updated: 2026-12-03
status: provisional
see-also:
  - "/docs/proposals/20260608-dynamic-csi-mount.md"
  - "/docs/proposals/20261018-csi-mount-attributes-passthrough.md"
---

# Independent Custom FUSE Runtime Injection

## Summary

Add a `csi-customfuse` runtime with an independent injection template and a
storage CLI provider for `customfuseplugin.csi.openkruise.io`. This extends the
existing dynamic CSI design without changing the CSI publish request format.

## Motivation

A user-provided FUSE client may need its own image, arguments and mounts while
sharing a Sandbox with standard CSI storage. Replacing the entire `csi` template
to install that client couples otherwise independent configuration. A dedicated
runtime lets deployments supply the custom client separately and choose whether
to reuse a CSI plugin or provide a separate one.

## Goals and Non-Goals

- Support standalone customfuse templates and coexistence with `csi`.
- Preserve opaque client parameters rather than requiring object-storage fields.
- Allow extensions to merge authorized request metadata with generated metadata.
- Do not install a default client image, implement a FUSE filesystem, or define
  an identity backend or provider-specific authorization policy.
- Do not merge user containers into AIO or add driver/socket conflict detection.

## Proposed Contract

### Runtime injection

`Sandbox.spec.runtimes` may contain `csi-customfuse`. Its template is selected by
that key from the effective injection configuration, including the user
ConfigMap override. A missing template produces an error.

Injection orders `csi`, `csi-customfuse`, then `agent-runtime`, independently of
declaration order. The custom runtime reuses CSI volume and workload-mount
handling. A conflicting sidecar name fails `csi-customfuse` injection and the
error names the container. For compatibility, `csi` and `agent-runtime` still
log the conflict and skip their own template. Injection order does not
guarantee service readiness.

The following JSON is the value of the `csi-customfuse` ConfigMap key for a
client sharing an existing CSI plugin. Replace the example image with a
compatible client and configure its plugin connection for your deployment.

```json
{
  "mainContainer": {
    "volumeMounts": [
      {"name": "mount-root", "mountPath": "/run/csi/mount-root", "mountPropagation": "HostToContainer"}
    ]
  },
  "csiSidecar": [
    {
      "name": "fuse-client",
      "image": "registry.example.com/fuse-client:v1",
      "restartPolicy": "Always",
      "securityContext": {"privileged": true},
      "volumeMounts": [
        {"name": "mount-root", "mountPath": "/run/csi/mount-root", "mountPropagation": "Bidirectional"}
      ]
    }
  ],
  "volume": [{"name": "mount-root", "emptyDir": {}}]
}
```

Only `mainContainer.env` and `mainContainer.volumeMounts` extend the first
workload container. Put sidecars under `csiSidecar` even though they appear
in the resulting Pod's init containers. Non-empty top-level `initContainers`,
`containers`, `labels` and `annotations` are rejected. Every referenced volume
must exist in the final Pod. If the Pod template or another injected runtime
such as `csi` already supplies the shared volumes, omit `volume` or use `[]`.
Bidirectional mount propagation requires a privileged container. Use only
trusted client images and grant privileges according to the client's needs.

The custom template remains independently injected when built-in services use
AIO. A deployment reusing a plugin defines it once; a deployment supplying a
separate plugin must assign its drivers and socket volumes deliberately.
Container-name checks do not establish unique driver/socket ownership.

### Storage CLI

The community CLI previously shipped with an empty registry. Its only built-in
provider now registers `customfuseplugin.csi.openkruise.io` and forwards the
publish request through the existing CSI client. It does not require `url`,
`source`, or other object-storage-specific fields. PV and per-mount attributes
continue to use the existing passthrough contract.

A matching CSI sidecar is planned but not included in this change. Deployments
must supply a compatible CSI Node service and expose its socket to
the caller at `/var/run/csi/sockets/customfuseplugin.csi.openkruise.io/csi.sock`.
This does not introduce discovery of arbitrary driver names or socket layouts.
Dynamic mount attributes cannot supply `sandboxId` or `authType`, including
case and whitespace variants. The community CLI does not issue identities.

### Authorization extension

The merge hook only sees metadata accepted by the entry point. E2B Claim and
Clone reject caller-supplied `security.agents.kruise.io/storage-auth` with HTTP
400 before mount resolution. The build hook may still generate this reserved
key. For E2B, merging explicit input requires an allowed provider key.
A Kubernetes SandboxClaim can carry an explicit storage-auth annotation in
`spec.annotations`, subject to cluster admission policy.
Only the annotation key returned by the existing build hook is considered.
With no build hook, no authorization metadata is generated; with no merge hook,
the existing generated value is retained. Hook failures propagate through the
existing caller error paths. An empty generated value leaves explicit request
authorization intact, including during Checkpoint restoration.

Formats and precedence remain extension-owned. This proposal does not change
checkpoint authorization inheritance or introduce authorization input limits.

## Compatibility and Security

Existing runtime names and CSI request formats remain unchanged. The new runtime
requires an explicit declaration and template. Users retain responsibility for
client images, privileges, socket sharing, mount propagation, credentials and
trust configuration. Runtime injection does not automatically configure an
identity service or distribute credentials to the custom client.

## Alternatives

Overriding `csi` alone avoids a new runtime name but couples the custom client's
configuration to unrelated CSI mounts. Treating the custom client as an arbitrary
runtime would not reuse the dedicated CSI workload-mount behavior or make its
ordering relative to a shared CSI plugin explicit.

## Validation

Unit tests cover standalone and coexisting templates, duplicate container names,
missing templates, user ConfigMap merging, mount configuration preservation,
opaque PV/request attributes, nil-hook behavior and request metadata forwarding.
A provider test verifies that validation accepts
non-object-storage parameters and leaves the request unchanged. These tests do
not establish compatibility with every third-party CSI implementation.
