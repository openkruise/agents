/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

const (
	InternalPrefix = "agents.kruise.io/"

	AnnotationLock            = InternalPrefix + "lock"
	AnnotationOwner           = InternalPrefix + "owner"
	AnnotationClaimTime       = InternalPrefix + "claim-timestamp"
	AnnotationRestoreFrom     = InternalPrefix + "restore-from"
	AnnotationSandboxTemplate = InternalPrefix + "sandbox-template"
	// AnnotationReclaimAdoptedFrom is stamped on the resuming Sandbox before its
	// donor Pod is patched, and removed once the donor Sandbox object is deleted.
	// Its JSON value records donor and Pod names and UIDs plus the receiver's
	// generation so retries can detect replacements and finish or unwind the transfer.
	AnnotationReclaimAdoptedFrom = InternalPrefix + "reclaim-adopted-from"
	// AnnotationReclaimDonorOf is stamped on the donor Sandbox at lock time so a
	// concurrent pool reconcile can tell a Pod that is mid-adoption apart from an
	// ordinary claimed one. Its value is the resuming Sandbox name.
	AnnotationReclaimDonorOf     = InternalPrefix + "reclaim-donor-of"
	AnnotationInitRuntimeRequest = InternalPrefix + "init-runtime-request"
	// AnnotationCheckpointName records the source Checkpoint name on the Sandbox for its initial creation.
	AnnotationCheckpointName = InternalPrefix + "checkpoint-name"
	// AnnotationCheckpointRestorePod records, on a shared-storage Checkpoint, the
	// name of the Pod restored from it. The Sandbox controller writes it before
	// creating that Pod and deletes it once the Pod is gone; the node daemon keeps
	// the artifacts while it is set.
	//
	// It is not a finalizer: CheckpointFinalizer is the only finalizer on a
	// Checkpoint and only the daemon removes it. Deleting this annotation
	// authorises artifact reclamation, so it is a safety-critical claim rather than
	// descriptive metadata. It deliberately does not take part in the
	// Sandbox-to-Checkpoint annotation propagation: a copied claim would keep
	// artifacts alive for a Pod that never restored from this checkpoint.
	AnnotationCheckpointRestorePod = InternalPrefix + "checkpoint-restore-pod"
	// AnnotationSandboxID records the referenced Sandbox ID on associated resources,
	// such as Checkpoints and TrafficPolicies; LabelSandboxID is the authoritative
	// identity for the Sandbox itself.
	AnnotationSandboxID     = InternalPrefix + "sandbox-id"
	AnnotationMemberlistURL = InternalPrefix + "memberlist-url"

	// AnnotationCleanupEnabled marks a sandbox as supporting recycle.
	AnnotationCleanupEnabled = InternalPrefix + "cleanup-enabled"
	// AnnotationCleanup triggers the sandbox recycle flow. Removed by the controller after successful recycle.
	AnnotationCleanup = InternalPrefix + "cleanup"
	// AnnotationCleanupRetainOnFailure controls how long the sandbox is retained after recycle failure.
	// Accepts a Go duration string (e.g., "5m") — the sandbox is retained for that duration and then
	// deleted via ShutdownTime. By default (unset), the sandbox is deleted immediately after recycle failure.
	// If the value is invalid, the sandbox is also deleted immediately with a warning log.
	AnnotationCleanupRetainOnFailure = InternalPrefix + "cleanup-retain-on-failure"
	// AnnotationUpdatedMetadataInClaim stores the keys of labels/annotations added or modified
	// during the claim flow (JSON format, keys only). Used by the recycle flow to reset metadata.
	AnnotationUpdatedMetadataInClaim = InternalPrefix + "updated-metadata-in-claim"

	// AnnotationExternalSandboxWebhook arms the external gate: when set to
	// "true" on a sandbox (via the SandboxTemplate pod template or the
	// SandboxClaim labels/annotations), the controller synchronously asks the
	// registered external component for approval before delivering mounts
	// after pod recreation and during claim post-processing. A SandboxClaim may
	// set this key only to "true"; false/other values are rejected. Absent by
	// default: sandboxes without it keep the legacy behavior unchanged.
	AnnotationExternalSandboxWebhook = InternalPrefix + "external-sandbox-webhook"

	AnnotationRuntimeURL         = InternalPrefix + "runtime-url"
	AnnotationRuntimeAccessToken = InternalPrefix + "runtime-access-token"
	// AnnotationRuntimeTLSPort advertises the port (e.g. "49984") on which the
	// sandbox's agent-runtime listens for HTTPS. Its absence means the runtime
	// only speaks plain HTTP. Clients combine it with locally loaded TLS
	// material to decide whether to reach the runtime over HTTPS.
	AnnotationRuntimeTLSPort = InternalPrefix + "runtime-tls-port"
	// AnnotationRuntimeTimeoutPolicy stores "none" or "<action>:<duration>"
	// for a delivered Sandbox. Timed policies use a positive whole-second Go
	// duration, for example "pause:5m0s". Legacy deliveries omit the annotation.
	AnnotationRuntimeTimeoutPolicy = InternalPrefix + "runtime-timeout-policy"
	// AnnotationPauseExpiresAt overrides the current completed pause's deletion
	// deadline after renewal. Its RFC3339 timestamp preserves subsecond precision.
	AnnotationPauseExpiresAt = InternalPrefix + "pause-expires-at"
	// AnnotationReservePausedSandboxDuration stores the internal paused-retention policy parsed by pkg/pausedretention.
	AnnotationReservePausedSandboxDuration = InternalPrefix + "reserve-paused-sandbox-duration"

	// AnnotationCleanupCandidate marks an auto-materialised SandboxTemplate as a
	// candidate for garbage collection. A future GC controller will verify that
	// no Sandbox or Checkpoint still references it before performing the actual
	// deletion.
	AnnotationCleanupCandidate = InternalPrefix + "cleanup-candidate"

	// AnnotationSecurityRules carries the normalized inline egress security
	// rules (a JSON array of SecurityRule) for one Sandbox. Only the Sandbox
	// Manager writes it; the Egress Policy Enforcer evaluates the rules under
	// the calling workload's verified identity.
	AnnotationSecurityRules = InternalPrefix + "security-rules"

	// AnnotationSecurityProfile carries the inline egress SecurityProfile for one Sandbox.
	AnnotationSecurityProfile = InternalPrefix + "security-profile"

	// AnnotationE2BNetwork carries the E2B outbound network policy for one Sandbox.
	AnnotationE2BNetwork = InternalPrefix + "e2b-network"

	// AnnotationTemplateBuildState tracks the persisted state of the two-phase
	// E2B Template Build protocol. Sandbox-manager is its sole writer.
	AnnotationTemplateBuildState = InternalPrefix + "build-state"

	// SandboxAnnotationPriority is the annotation key for sandbox priority.
	// If not set, the default value is 0.
	// Larger values indicate higher priority.
	// Note: SandboxSet creates sandboxes with priority 0 by default.
	// Sandbox Manager or Sandbox Claim creates high-priority sandboxes by default.
	SandboxAnnotationPriority = "agents.kruise.io/sandbox-priority"

	// SandboxHashWithoutImageAndResources represents the key of sandbox hash without image and resources.
	// Deprecated, use SandboxHashImmutablePart instead
	SandboxHashWithoutImageAndResources = "sandbox.agents.kruise.io/hash-without-image-resources"

	// SandboxHashImmutablePart represents the key of sandbox hash than exclude immutable part of sandbox
	// e.g. metadata, image and resources
	SandboxHashImmutablePart = "sandbox.agents.kruise.io/hash-immutable-part"
)

// Values of AnnotationRuntimeTimeoutPolicy. Timed actions include a duration
// when stored, whereas none is stored verbatim.
const (
	RuntimeTimeoutActionKill  = "kill"
	RuntimeTimeoutActionPause = "pause"
	RuntimeTimeoutActionNone  = "none"
)

// Values of AnnotationTemplateBuildState.
const (
	// TemplateBuildStateReserved marks an E2B reservation whose complete build
	// input has not been submitted yet.
	TemplateBuildStateReserved = "reserved"
	// TemplateBuildStateSubmitted marks a logical Template whose complete build
	// input is persisted and may be reconciled by the controller.
	TemplateBuildStateSubmitted = "submitted"
)

// Security annotations
const (
	SecurityMetadataPrefix = "security." + InternalPrefix

	// AnnotationTokenRefreshStatus records token expiration for refresh.
	AnnotationTokenRefreshStatus = SecurityMetadataPrefix + "token-status"
	// AnnotationStorageAuth describes the authorization scope of storage mounts.
	AnnotationStorageAuth = SecurityMetadataPrefix + "storage-auth"
)

// E2B annotations

const (
	E2BPrefix = "e2b." + InternalPrefix

	AnnotationEnvdAccessToken = E2BPrefix + "envd-access-token"
	AnnotationEnvdURL         = E2BPrefix + "envd-url"
	// AnnotationReturnSandboxIP opts a Sandbox into returning its IP at creation.
	AnnotationReturnSandboxIP = E2BPrefix + "return-sandbox-ip"
	// AnnotationCSIVolumeConfig is the annotation key for CSI mount configuration.
	AnnotationCSIVolumeConfig = E2BPrefix + "csi-volume-config"
	// MetadataKeySecurityRules is the reserved E2B metadata key for the legacy
	// JSON array of inline security rules. The E2B API reads this key, and
	// sandboxcr validates and writes the rules to AnnotationSecurityRules.
	// Only the system can write AnnotationSecurityRules directly.
	MetadataKeySecurityRules = E2BPrefix + "security-rules"
)

// AnnotationUpgradeResumeTrigger is set by SandboxUpdateOps on a paused sandbox
// to trigger the resume phase of a two-phase upgrade. The sandbox controller
// enters the Upgrading phase and resumes the sandbox using the OLD template.
// Once resume succeeds (SandboxUpgradingReasonResumeSucceed), SandboxUpdateOps
// patches the template and removes this annotation to trigger the actual
// pod replacement.
const AnnotationUpgradeResumeTrigger = InternalPrefix + "upgrade-resume-trigger"

// IsUpgradeResumeTriggered reports whether a two-phase upgrade has asked the
// sandbox to resume before its template is patched.
func IsUpgradeResumeTriggered(annotations map[string]string) bool {
	return annotations[AnnotationUpgradeResumeTrigger] == True
}

// AnnotationPodProbe carries the Sandbox's probe definitions in the format of the
// PodProbeMarker Serverless protocol. The sandbox controller writes it when the
// Pod is created; serverless platforms consume it at creation and do not re-read a
// later patch, so probe edits only reach a running pod through recreation. Real
// nodes do not use it — they get a PodProbeMarker executed by kruise-daemon.
// See: https://openkruise.io/docs/user-manuals/podprobemarker#support-for-serverless-scenarios
const AnnotationPodProbe = "kruise.io/podprobe"
