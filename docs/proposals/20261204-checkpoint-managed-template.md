---
title: Checkpoint-managed restore templates and direct cloning with SandboxClaim
authors: []
reviewers: []
creation-date: 2026-12-04
last-updated: 2026-12-10
status: provisional
---

# Checkpoint-managed restore templates and direct cloning with SandboxClaim

## 1. Background and goals

After creating Checkpoints for different custom environments, users must currently retain the corresponding SandboxSets. Even with zero replicas, they must maintain the mapping between templates and snapshots and coordinate their cleanup.

This proposal makes **Checkpoint the single entry point for managing custom environments**. During snapshot creation, the platform automatically records the restore template version and configuration differences and protects the referenced template. Users no longer need to maintain empty SandboxSets or save Pod specs separately. After snapshot creation succeeds, a new Sandbox can be created from the Checkpoint even if the source Sandbox and SandboxSet have been deleted, with OSS mounts specified in the restore request.

“Retain only the Checkpoint” means that users manage only this environment asset. The platform must still retain snapshot data and the managed template. Checkpoint does not automatically back up external dependencies such as images, Secrets, PVs, or OSS data.

## 2. Overall design

Reuse the existing OpenKruise SandboxTemplate and snapshot cloning mechanisms. Record the baseline SandboxTemplate version when creating a Sandbox. A Checkpoint fixes its reference to that version and stores two separate fields: `status.sandboxTemplateDelta` stores configuration differences between the source Sandbox and the baseline SandboxTemplate for the Claim to assemble a new Sandbox CR; `status.podTemplateDelta` retains the existing Pod patch construction, format, and replay logic for Pod creation. Multiple Checkpoints can share the same baseline template without creating a duplicate template for each snapshot.

Two modes can coexist in a cluster:

- **Legacy mode**: When a Checkpoint specifies `spec.podName`, or the Sandbox specified by `spec.sandboxName` has no template annotation, preserve the existing `podTemplateDelta` construction and pause/resume logic. Do not backfill annotations or migrate existing Checkpoints.
- **New mode**: When a Checkpoint does not specify `spec.podName`, specifies `spec.sandboxName`, and the source Sandbox has a template annotation, record the fixed SandboxTemplate name, UID, and `sandboxTemplateDelta` in addition to the existing `podTemplateDelta`. SandboxClaim uses these records to assemble a new Sandbox CR. Normal pause and resume retain their existing logic.

During snapshot creation, first select the entry point from the Checkpoint target fields, then check the source Sandbox's template annotation. Specifying `spec.podName` always selects legacy mode. Eligibility for independent cloning through SandboxClaim is determined by the template record and Sandbox configuration restore data persisted in Checkpoint status.

```text
SandboxSet ──generates or references──> SandboxTemplate (immutable version)
    └─creates──> Sandbox (annotations record the template name)
                 └─creates snapshot──> Checkpoint
                                        └─status records the template name, UID,
                                          sandboxTemplateDelta and podTemplateDelta

Initial clone:
SandboxClaim.checkpointName
           └─baseline SandboxTemplate + sandboxTemplateDelta
                └─assemble Sandbox CR and apply the requested mount configuration
                     └─initial Pending: generate Pod and perform runtime injection
                          └─replay the source Checkpoint's podTemplateDelta and use its snapshot ID
                               └─create Pod and deliver Sandbox after initialization

Subsequent pause/resume:
New Sandbox ──creates its own Checkpoint──> resumes through the existing flow
```

- Checkpoint does not depend on the lifecycle of the source Sandbox or SandboxSet.
- Checkpoint references a SandboxTemplate in the same namespace and records its name and UID to prevent incorrect association after a resource is recreated with the same name. Multiple Checkpoints can share the template; do not set an ownerReference pointing to a single Checkpoint.
- Restore directly creates a new Sandbox without looking up a warm pool or creating a temporary SandboxSet.
- The restored Sandbox is an independent instance, not a child resource subject to Checkpoint garbage collection. The Claim's source Checkpoint participates only in CR assembly and initial Pod creation. After initial Pod creation succeeds, subsequent pause and resume use the new Sandbox's own Checkpoint.

## 3. Interface design

The following describes the target design, not a claim that the current branch implements it completely. Add a separate `status.sandboxTemplateDelta` to store Sandbox configuration differences. `status.podTemplateDelta` continues to store the existing Pod patch, with its format, construction, and replay logic unchanged.

### Record the baseline template on Sandbox

Sandbox already has two source labels, but the value of `sandbox-template` is inconsistent:

- `agents.kruise.io/sandbox-pool`: Records the name of the SandboxSet that created the Sandbox, such as `user-env-pool`.
- `agents.kruise.io/sandbox-template`: In inline mode, also records the SandboxSet name. In templateRef mode, records the referenced SandboxTemplate name. SandboxClaim and E2B pool claims retain this logic, and warm claims preserve the original value. E2B snapshot cloning writes the name of the SandboxTemplate associated with the snapshot and does not write the top-level `sandbox-pool` label by default.

Based on their names, assigning “pool name” and “actual template version name” consistently to these labels would be more intuitive:

```yaml
labels:
  agents.kruise.io/sandbox-pool: user-env-pool
  agents.kruise.io/sandbox-template: user-env-template-v1
```

However, `sandbox-template` already has consumers beyond source tracking:

- Stock claims: `IndexSandboxPool` builds its index through `GetTemplateFromSandbox`, which preferentially reads this label, while SandboxClaim and E2B pool claims query by SandboxSet name. Changing the inline label to the template version name would make existing stock undiscoverable, causing cold starts or `no stock` errors.
- E2B responses: Create, snapshot clone, detail, List, and Connect responses read this label through `GetTemplate()` and return it as `templateID`. Changing the value would change the template identifier seen by existing clients.
- Monitoring: `sandbox_info` uses this label as the `sandbox_template` dimension. Changing its value would affect existing monitoring queries.

Unifying this label therefore requires coordinated changes to the stock index and E2B responses, plus compatibility handling for existing Sandboxes and mixed versions of the components. The scope and regression risk are too large for an incidental change in this Checkpoint feature. **This proposal preserves existing label assignment and consumption logic and adds an annotation with the same name specifically to record the actual baseline template version.**

SandboxSet already supports inline template materialization. This proposal must ensure that the corresponding version exists at every creation entry point in the new version and write it to top-level `metadata.annotations` when creating the Sandbox CR. **Sandboxes cold-created through E2B or SandboxClaim after a stock miss must also receive the `agents.kruise.io/sandbox-template` annotation at CR creation, recording the actual baseline template version name.** Inline mode generates an immutable SandboxTemplate from the effective configuration. templateRef mode directly records the actual referenced immutable version without making an additional template copy. The new annotation is not written to Pod annotations and does not participate in the existing stock index or E2B `templateID` selection. Existing Sandboxes do not receive backfilled annotations.

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: Sandbox
metadata:
  name: source-sandbox
  namespace: tenant-a
  labels:
    agents.kruise.io/sandbox-pool: user-env-pool
    agents.kruise.io/sandbox-template: user-env-pool
  annotations:
    agents.kruise.io/sandbox-template: user-env-template-v1
```

`agents.kruise.io/sandbox-template` is a proposed system annotation maintained by the platform and cannot be overridden by users. It records a specific template version, not a SandboxSet name. Updating a pool template must not directly change existing Sandboxes' annotations to the latest version. The baseline template must contain the complete Sandbox runtime configuration, and its version contents must remain immutable.

### Create snapshots and store two delta layers

Checkpoint retains the existing target and snapshot content fields. **New mode must specify the source Sandbox through `spec.sandboxName` without setting `spec.podName`.** Select the mode during snapshot creation as follows:

| Checkpoint target | Source Sandbox template annotation | Mode |
| --- | --- | --- |
| `spec.podName` specified | Present or absent | Legacy mode |
| `spec.podName` not specified, `spec.sandboxName` specified | Absent | Legacy mode |
| `spec.podName` not specified, `spec.sandboxName` specified | Present | New mode; validate the template reference |

When both target fields are specified, retain the existing precedence of `spec.podName` and use legacy mode. Example of new mode:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: Checkpoint
metadata:
  name: user-env-v1
  namespace: tenant-a
spec:
  sandboxName: source-sandbox
  persistentContents:
    - filesystem
  keepRunning: true
```

**Both modes reuse the existing `podTemplateDelta` logic.** The existing Pending flow attempts to build `status.podTemplateDelta` by default when the source Sandbox and Pod exist and the Pod is not being deleted. It does not require `persistentContents` to explicitly include `podInfo`. The delta records a limited patch from the current `Sandbox.spec.template` to the actual Pod: regular containers already in the template record only names and Resources differences; containers and initContainers outside the template retain their complete configuration; all actual Pod volumes are recorded, and container order is recorded under the existing conditions. Pod metadata is excluded. In the current version, Sandbox supports only inline `spec.template` and no longer provides `spec.templateRef`. SandboxSet independently retains `spec.templateRef` and expands it into an inline template before Sandbox creation. This proposal leaves the existing builder behavior and patch format unchanged. A `podInfo`-only Checkpoint succeeds immediately after construction; filesystem/memory Checkpoints continue with remote snapshot creation. A successfully built patch may also be empty.

**Legacy mode: Preserve existing behavior.** Specifying `spec.podName` does not enable new mode even if the corresponding Sandbox has a template annotation. A Sandbox specified through `spec.sandboxName` without a template annotation also uses legacy mode, covering existing and directly created Sandboxes. Existing objects and Checkpoints are not migrated.

**New mode: Also store Sandbox configuration differences.** When a Checkpoint does not specify `spec.podName`, specifies `spec.sandboxName`, and the source Sandbox has a template annotation, read the specific template version from its top-level annotation, validate that the template exists and is not being deleted, and write its name and UID to the proposed status fields. This version does not establish template finalizer reference protection. Add `status.sandboxTemplateDelta` to store restorable configuration differences between the baseline template and the source Sandbox for assembling a new Sandbox CR. An empty annotation value or invalid template must produce an explicit error, not a silent fallback to legacy mode.

```yaml
status:
  sandboxTemplateName: user-env-template-v1
  sandboxTemplateUID: <template object UID>
  sandboxTemplateDelta: <configuration patch from the baseline SandboxTemplate to the source Sandbox>
  podTemplateDelta: <existing patch from the Sandbox CR template to the actual Pod>
```

The two delta layers have the following storage and application scopes:

| Field | Stored content | Application stage |
| --- | --- | --- |
| `status.sandboxTemplateDelta` | Restorable configuration differences between the fixed SandboxTemplate and the source Sandbox: inline `Sandbox.spec.template` (including business labels/annotations), plus `spec.runtimes`, `spec.probes`, `spec.pauseStrategy`, `spec.lifecycle`, and `spec.volumeClaimTemplates`. Includes additions, modifications, and deletions of fields and list items such as containers and volumes; unchanged parts inherit the baseline template | Restore all listed configuration in one pass when the Claim assembles a new Sandbox CR |
| `status.podTemplateDelta` | Existing builder output: Resources differences for regular containers, containers/initContainers outside the template, all actual Pod volumes, and container order recorded under existing conditions | Replay the Claim's source Checkpoint patch during initial Pending Pod creation; subsequent pause/resume uses the Sandbox's own Checkpoint |

For example, the baseline template has `app:v1` and CPU=1. After a claim, the Sandbox template has `app:v2`, CPU=2, and an added business annotation. The actual Pod also contains the injected `agent-runtime` and volumes. `sandboxTemplateDelta` stores differences in image, template resources, and the business annotation. The Claim combines the baseline template with this delta to assemble a Sandbox CR with `app:v2` and CPU=2. During initial Pod creation, the existing injection and `podTemplateDelta` replay flow supplies the actual Pod's injected containers, resource differences, and volumes.

`sandboxTemplateDelta` uses separate configuration delta construction and replay logic against the SandboxTemplate version fixed in status. It preserves addition, modification, and deletion semantics for fields and list items. `podTemplateDelta` continues to use the existing builder and replay function. The two patches apply to Sandbox CR configuration and the generated Pod, respectively.

`podTemplateDelta` does not save general differences such as image, env, or command for containers already in the template. `sandboxTemplateDelta` stores changes from the baseline template to the Sandbox instance template. It does not add the ability to bypass the Sandbox template and directly modify actual Pod images. Existing image validation in the pause path remains unchanged.

Metadata here means business configuration in the Pod template, not a copy of `Sandbox.metadata` or all actual Pod metadata. The old Pod's UID, ownerReference, instance ID, IP, runtime binding information, and short-lived credentials must not be replayed as configuration differences. New instances receive newly allocated identities. Top-level Sandbox annotations for template source, networking, and dynamic mounts follow their respective configuration semantics.

A Volume is a volume definition, such as emptyDir, persistentVolumeClaim, configMap, secret, projected, or CSI, not a backup of files in the volume. `sandboxTemplateDelta` stores differences in Sandbox template volumes and volumeMounts. `podTemplateDelta` still stores all actual Pod volumes; volumes with the same name retain the replacement semantics of deleting the old definition before writing the complete definition. Other template configuration follows the existing inheritance rules, and dynamic mounts continue to be preserved according to existing configuration semantics.

The example saves a filesystem environment. To retain process state, add memory within the snapshot backend's supported scope, subject to the restrictions in Section 5. Without `ttlAfterFinished`, TTL-based automatic cleanup does not occur.

### Restore from a snapshot

SandboxClaim adds `spec.checkpointName`, mutually exclusive with the existing `spec.templateName`. The former clones from a Checkpoint; the latter preserves the existing behavior of claiming from a SandboxSet. Checkpoint references must be within the same namespace.

**Independent cloning is allowed only when Checkpoint status records a SandboxTemplate.** If `status.sandboxTemplateName` is missing, return an error stating that the Checkpoint has no recorded restore template and does not support independent cloning. Do not fall back to legacy mode, look up a warm pool, or rely on the source Sandbox to supply missing configuration. This admission restriction applies only to creating new Sandboxes through `checkpointName` and does not affect the existing pause/resume behavior of legacy Checkpoints.

With a template record present, still validate that the Checkpoint has succeeded, is not being deleted, has a valid remote snapshot ID, and references a template that exists, is not deleted, and has a matching UID. A `podInfo` Checkpoint containing only Pod configuration without remote snapshot data cannot be cloned independently. The Claim applies `sandboxTemplateDelta` against the baseline already recorded in the Checkpoint, without switching templates when the source Sandbox's current annotation changes. Both deltas may be empty: an empty `sandboxTemplateDelta` means directly inheriting the baseline configuration; an empty `podTemplateDelta` retains the existing no-patch behavior. Nonempty patches must not be an admission requirement for independent cloning.

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SandboxClaim
metadata:
  name: restore-user-env
  namespace: tenant-a
spec:
  checkpointName: user-env-v1
  replicas: 1
  claimTimeout: 5m
  waitReadyTimeout: 3m
  dynamicVolumesMount:
    - pvName: tenant-oss-pv
      mountPath: /workspace/data
      subPath: project-a
      readOnly: false
```

Checkpoint mode always creates new instances and is not controlled by `createOnNoStock`. The first version does not support rewriting snapshot images or startup behavior through `inplaceUpdate` or `command`.

## 4. Snapshot creation and restore flows

### Create a snapshot

1. Use the existing Checkpoint Pending flow to obtain the source Sandbox and Pod and build `status.podTemplateDelta` with the existing builder. This step remains unchanged in both modes.
2. Determine whether to save Sandbox configuration differences. Use legacy mode if `spec.podName` is specified or the source Sandbox obtained through `spec.sandboxName` has no template annotation. Only the `spec.sandboxName` entry point with a template annotation validates the fixed template and records its name and UID. Subsequent retries use the fixed reference without switching to the latest template.
3. In new mode, separately build `status.sandboxTemplateDelta` to store differences in the Pod template and the five Sandbox configuration fields listed in Section 3 between the baseline SandboxTemplate and the source Sandbox. Fix configuration before snapshot creation without copying the old runtime identity. `podTemplateDelta` remains the existing Pod patch.
4. Reuse the existing snapshot creation flow. New mode reports independent restorability only after the template reference and Sandbox configuration restore data are persisted and the remote snapshot succeeds. After failures or controller restarts, converge idempotently using the fixed reference. Section 6 describes temporary Checkpoint cleanup semantics.

### Create a new Sandbox from a Checkpoint

1. Read the source Checkpoint specified by the Claim and return an error if status has no template record. Validate success status, deletion status, remote snapshot ID, and tenant permissions. Read the template by its recorded name and validate its UID; no longer assume that the template and Checkpoint have the same name.
2. Assemble a new Sandbox CR in one pass from the fixed SandboxTemplate and `sandboxTemplateDelta`, restoring `spec.template` and the saved differences in the five Sandbox configuration fields. Record the baseline template name in a top-level annotation, then apply the mount configuration that this request is allowed to override. Do not mix actual Pod injection content from `podTemplateDelta` into the new CR's Pod template.
3. During the Sandbox's initial Pending Pod creation, explicitly obtain `podTemplateDelta` and the remote snapshot ID from the Claim's source Checkpoint. Generate the Pod from the assembled Sandbox CR template, perform existing runtime injection, then apply `podTemplateDelta` with the existing replay function and pass the snapshot ID to the backend restore flow. Retries after creation failure continue to use the same source Checkpoint.
4. After initial Pod creation succeeds, subsequent pause/resume no longer reads or replays the Claim's source Checkpoint. Allocate a new identity and obtain valid credentials for the new instance. Deliver it after runtime initialization and OSS mounting complete. Sandbox Running and Ready=True are necessary conditions; mount failure must not count as successful delivery.
5. Reuse SandboxClaim's batch, timeout, and result status semantics. Retries or controller restarts must not deliver the same replica twice. The entire process is independent of the source Sandbox and SandboxSet.

### Subsequent pause and resume

When the new Sandbox is paused later, use the existing flow to create its own Checkpoint, whose `podTemplateDelta` is still built by the existing builder. If the template annotation conditions are met, also save `sandboxTemplateDelta` so other Claims can clone new instances in the future.

To resume the current Sandbox, use the existing read flow to obtain its own Checkpoint, generate a Pod from the current Sandbox template, and apply that Checkpoint's `podTemplateDelta`. `sandboxTemplateDelta` is used by Claims to create new Sandbox CRs and does not participate in normal resume of existing Sandboxes. The source Checkpoint initially referenced by the Claim is not a source for subsequent resume.

| Scenario | Handling |
| --- | --- |
| Claim assembles a new Sandbox CR | Fixed SandboxTemplate + source Checkpoint's `sandboxTemplateDelta` |
| New Sandbox creates its first Pod in Pending phase | Assembled Sandbox CR template + source Checkpoint's `podTemplateDelta`, using the corresponding remote snapshot ID |
| New Sandbox subsequently pauses/resumes | Existing flow and the Sandbox's own Checkpoint; no longer use the Claim's source Checkpoint |
| Sandbox image, env, or other configuration changes while paused, requiring Pod recreation on resume | Existing restore behavior using the current template and original Pod patch; do not overwrite Sandbox configuration with `sandboxTemplateDelta` |
| Existing Sandboxes and legacy Checkpoints | Existing pause/resume logic; Checkpoints without a recorded restore template do not support independent cloning by Claims |

The modes differ only in Sandbox configuration storage and independent cloning capability. Normal pause/resume retains the existing `podTemplateDelta` construction, reading, and replay behavior. Backend identity and network restore protocols and temporary Checkpoint cleanup semantics also remain unchanged.

## 5. Restore configuration rules and capability boundaries

The following rules apply when a Claim clones a new Sandbox from a Checkpoint. Normal pause/resume of existing Sandboxes retains the flow described in Section 4.

| Configuration | Restore rule |
| --- | --- |
| Images, software environment, container structure, and base resources | The Claim restores the Sandbox CR template from the fixed SandboxTemplate and `sandboxTemplateDelta`; initial Pod creation then applies the source Checkpoint's `podTemplateDelta`. Subsequent changes to the source SandboxSet have no effect |
| OSS dynamic mounts | Reuse `dynamicVolumesMount`. An omitted or empty list inherits the saved configuration; a nonempty list replaces the entire dynamic mount configuration, preserving mountPath, subPath, readOnly, and other information |
| Business Pod template metadata | `sandboxTemplateDelta` saves and restores template label/annotation differences; do not replay the old instance's identity or binding information |
| `runtimes`, `probes`, `pauseStrategy`, `lifecycle` | Restore the source Sandbox's corresponding configuration from the fixed SandboxTemplate and `sandboxTemplateDelta`. Overridable fields and automatic pause rules retain existing Claim capabilities and restore compatibility validation |
| PVC templates and actual volume references | `sandboxTemplateDelta` saves configuration differences in `volumeClaimTemplates`; `podTemplateDelta` retains actual Pod volume definitions. Saving configuration is not a backup of PV data. Independent cloning validates references, permissions, and instance associations by volume type; a volume reference bound to the source instance cannot simply be treated as usable by the new instance |
| Identity and credentials | Allocate new identities and obtain valid credentials for new instances; do not reuse the old instance's short-lived credentials |

Checkpoint saves mount configuration, not OSS data or a reusable runtime mount instance. Restore requires fresh authorization and mounting.

**Restoring the software environment does not mean that processes can switch storage transparently.** Old file handles and mount state in a memory snapshot may conflict with the requested mount configuration. The first version prioritizes filesystem environment restore. For snapshots containing memory, the ability to change mount configuration must be verified against the snapshot backend. Reject unverified combinations explicitly rather than claiming that they work merely because the Pod spec has been updated.

## 6. Lifecycle and cleanup

### SandboxTemplate lifecycle boundaries

This version does not include a SandboxTemplate controller, template finalizers, deletion reference scans, or the associated shared-template update validation. Ordinary template webhooks and Build Version validation remain in place.

Checkpoint still fixes the template name and UID and validates template existence, deletion status, and UID matching at snapshot creation and restore entry points. These read-time validations are not lifecycle protection. Consumers must retain the baseline templates required for restore; deleting a template may cause subsequent clones to fail. Template reference protection will be implemented separately, without bulk migration of existing resources.

### Checkpoints and delivered instances

- User snapshots do not set ownerReferences pointing to the source Sandbox/SandboxSet. Deleting the source objects does not trigger deletion of snapshots or managed templates.
- Temporary Checkpoints created by pause and upgrade retain their temporary-resource lifecycle and are not kept permanently just because they record a template. When a template reference exists, release it after temporary Checkpoint deletion completes. Legacy mode is unchanged, and cleanup after successful resume must not delete user snapshots accidentally.
- When a user deletes a Checkpoint or its TTL expires, the platform rejects new restore requests and cleans up the remote snapshot through the Checkpoint's own finalizer. This version does not provide reference-based cleanup protection for shared templates.
- For Sandboxes whose initial Pod creation is not yet complete, the platform tracks their source Checkpoint references and delays remote cleanup to prevent snapshot deletion from breaking initial restore. Release this initial-restore reference after initial Pod creation succeeds; subsequent pause/resume uses the Sandbox's own Checkpoint. Releasing the reference does not automatically delete user snapshots, and Checkpoint deletion does not cascade to delivered Sandboxes.
- Deleting a SandboxClaim still removes only the request object, not delivered Sandboxes.

## 7. Implementation scope and acceptance criteria

The current branch already has Checkpoint-managed templates and a Claim cloning entry point but has not yet separated out `sandboxTemplateDelta`. Implementation must preserve the existing `podTemplateDelta` flow and connect Sandbox configuration storage and restore to the separate field. The following are target changes and acceptance criteria, not a claim that the current implementation already satisfies them.

Main changes:

- Sandbox creation flow: Cover SandboxSet warm creation and cold creation through E2B and SandboxClaim after stock misses. Write the actual template version annotation consistently at CR creation, ensuring that the baseline template contains the complete runtime configuration and its version is immutable.
- CRDs and validation: Add `checkpointName`, template name/UID in Checkpoint status, and `sandboxTemplateDelta`. Implement mutually exclusive Claim sources, template-record admission, and reference permission validation. Keep the existing `podTemplateDelta` field unchanged.
- Checkpoint controller: Preserve existing `podTemplateDelta` construction. Use target fields and source Sandbox annotations to determine whether to also save a fixed template reference and `sandboxTemplateDelta`, covering the Pod template, business metadata, and differences in the five Sandbox configuration fields.
- SandboxClaim controller: Add a creation branch for Checkpoint sources and return an error when status has no template record. Assemble a new Sandbox CR from the fixed template and `sandboxTemplateDelta`, reusing existing dynamic mount and initialization capabilities.
- Sandbox controller: Connect source Checkpoint reads for initial Pending Pod creation and pass `podTemplateDelta` and the snapshot ID into the existing generation, injection, and replay flow. After initial creation succeeds, subsequent pause/resume retains existing behavior and uses the Sandbox's own Checkpoint.
- SandboxTemplate: Retain the CRD, ordinary webhooks, and Checkpoint fixed-reference validation. The controller and its finalizer reference protection are outside this version's scope.
- Shared logic: Reuse template construction, configuration inheritance, and runtime initialization capabilities. Place shared logic in neutral modules; independent controllers must not depend directly on sandbox-manager.

Acceptance focus:

- SandboxSet warm creation and E2B/SandboxClaim cold creation all write the template annotation at the top level of new Sandbox CRs, using the actual baseline template version name. Cover both inline and templateRef SandboxSet sources; generated Sandboxes always use inline `spec.template`.
- Existing Sandboxes without template annotations, existing Checkpoints, and the original SandboxSet claim path retain existing behavior without backfilling or migration. Both modes retain the existing `podTemplateDelta` format, limited field scope, and replay behavior.
- `sandboxTemplateDelta` saves corresponding differences in image, env, command, resources, business metadata, `runtimes`, `probes`, `pauseStrategy`, `lifecycle`, and `volumeClaimTemplates`. Cover additions, modifications, deletions, and no differences, allowing Claims to restore Sandbox CRs from the delta.
- Initial Pending Pod creation uses the Claim's source Checkpoint `podTemplateDelta` and snapshot ID. Cover actual injected containers, Volumes, container order under existing conditions, and empty patches. Retries after creation failure continue to use the same source.
- After initial Pod creation succeeds, multiple pause/resume cycles use only the new Sandbox's own Checkpoint, without reading or replaying the Claim's source Checkpoint. Sandboxes with template annotations also retain their original resume behavior; configuration changes must not cause `sandboxTemplateDelta` to overwrite current Sandbox configuration.
- `checkpointName` produces an explicit error when status has no template record. Missing templates, UID mismatches, deletion in progress, and invalid snapshot data must also be rejected without silent degradation.
- After snapshot creation succeeds and the source Sandbox and SandboxSet are deleted, referencing only the Checkpoint restores the software environment and uses the specified OSS subPath. Cover repeated cloning, restart retries, mount failure, and initialization with a new identity.
- Cover snapshot deletion/TTL, release of initial-restore references, temporary Checkpoint cleanup, and concurrent restore. Template deletion protection by a SandboxTemplate controller is excluded from this version's acceptance criteria.

References for checking current behavior:

- [Pod delta construction and application](../../pkg/controller/checkpoint/utils.go): The existing builder records only limited fields and excludes Pod metadata. This proposal preserves that behavior and compares the fixed baseline template with the source Sandbox's inline template when separately building `sandboxTemplateDelta`.
- [Delta consumption during Pod creation](../../pkg/controller/sandbox/core/pod_control.go): Reuse the existing PodTemplateDelta application point. Initial Claim restore must explicitly obtain the source Checkpoint's Pod patch and snapshot ID.
- [Reading the Sandbox's own Checkpoint for resume](../../pkg/controller/sandbox/core/checkpoint.go): Subsequent pause/resume uses the Sandbox's own Checkpoint and preserves existing restore data reads and cleanup.
- [Manager snapshot cloning](../../pkg/sandbox-manager/infra/sandboxcr/clone.go) and [CheckpointRestore upgrades](../../pkg/controller/sandbox/core/upgrade_control.go): References for reuse and boundaries of existing restore flows. This proposal explicitly connects the new Claim's initial Pod restore entry point without incidental changes to upgrade policy.
