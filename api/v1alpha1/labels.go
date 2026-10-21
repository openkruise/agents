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
	// LabelSandboxPool identifies which SandboxSet generated the sandbox.
	// Used by the recycle flow to find the origin SandboxSet.
	LabelSandboxPool = InternalPrefix + "sandbox-pool"
	// LabelSandboxTemplate identifies which template generated the sandbox
	LabelSandboxTemplate = InternalPrefix + "sandbox-template"
	// LabelTemplateName is carried only by SandboxTemplate objects: it
	// groups the independent build Versions of one public template name,
	// and its value is the E2B templateID. It is never set on Sandboxes,
	// Pods, Checkpoints, or recovery templates.
	LabelTemplateName = E2BPrefix + "template-name"
	// LabelSandboxIsClaimed indicates whether the sandbox has been claimed by user
	LabelSandboxIsClaimed = InternalPrefix + "sandbox-claimed"
	// LabelSandboxClaimMethod records the latest exposed claim method, not delivery success.
	// Values are ClaimMethodColdStart, ClaimMethodHotStart, or ClaimMethodCheckpoint.
	LabelSandboxClaimMethod = InternalPrefix + "claim-method"

	// ClaimMethodColdStart is recorded when the claim creates a new sandbox.
	ClaimMethodColdStart = "cold-start"
	// ClaimMethodHotStart is recorded when the claim takes a pooled sandbox,
	// including one that is still creating.
	ClaimMethodHotStart = "hot-start"
	// ClaimMethodCheckpoint indicates that a new Sandbox is created from a Checkpoint.
	ClaimMethodCheckpoint = "checkpoint"
	// LabelSandboxSource records which control plane handled this sandbox instance.
	// Values are SandboxSourceE2B and SandboxSourceK8s. sandbox-manager is an
	// optional layer above agent-sandbox-controller, so an absent label means the
	// controller alone handled the instance and is equivalent to SandboxSourceK8s.
	// Attribution is mutually exclusive: the component that handled the instance is
	// the one exposing its operation metrics, which is why the values match the
	// Prometheus source label.
	LabelSandboxSource = InternalPrefix + "sandbox-source"

	// SandboxSourceE2B marks an instance handled by sandbox-manager.
	SandboxSourceE2B = "e2b"
	// SandboxSourceK8s marks an instance handled only by agent-sandbox-controller.
	SandboxSourceK8s = "k8s"

	// LabelSandboxClaimName indicates the name of the SandboxClaim that claimed this sandbox
	LabelSandboxClaimName = InternalPrefix + "claim-name"
	LabelTemplateHash     = InternalPrefix + "template-hash"
	// LabelSandboxReservedFailed marks a failed sandbox retained for debugging.
	LabelSandboxReservedFailed = InternalPrefix + "reserved-failed-sandbox"
	// LabelSandboxName carries the owning Sandbox's name on its pod, written only
	// when the name fits the 63-character label-value limit. TrafficPolicy falls
	// back to this key for pods created before the controller stamped
	// LabelSandboxUID, since it is the only sandbox identity label they carry.
	LabelSandboxName = InternalPrefix + "sandbox-name"
	// LabelSandboxUID carries the owning Sandbox's metadata.uid on its pod. A UID
	// is always 36 characters of [0-9a-f-] and therefore always a valid label
	// value, so unlike LabelSandboxName the controller writes it on every pod and
	// TrafficPolicy prefers to select by it.
	LabelSandboxUID = InternalPrefix + "sandbox-uid"
	// LabelAllowInternetAccess lets a GlobalTrafficPolicy select Pods with internet access disabled.
	// For E2B sandboxes it defaults to "true". An explicit false sets it to "false" in TrafficPolicy mode.
	// In annotation mode the label stays "true" and the e2b-network annotation carries the setting.
	LabelAllowInternetAccess = InternalPrefix + "allow-internet-access"
	// LabelSandboxID stores the authoritative ID of a Sandbox when it has one.
	LabelSandboxID = InternalPrefix + "sandbox-id"

	// LabelSandboxUpdateOps marks which SandboxUpdateOps is operating on this sandbox.
	LabelSandboxUpdateOps = InternalPrefix + "update-ops"
	// LabelSandboxUpgradeFailed marks a sandbox whose upgrade has failed.
	// The controller sets it when the Upgrading condition reports a failure reason
	// and removes it once the sandbox is no longer in a failed state.
	LabelSandboxUpgradeFailed = InternalPrefix + "upgrade-failed"

	// PodLabelTemplateHash is pod template hash
	PodLabelTemplateHash = "pod-template-hash"

	// CheckpointLabelSandboxName is the checkpointed sandbox name, written only
	// when the name fits the 63-character label-value limit. It exists to keep
	// selectors written against earlier versions working; new consumers should
	// select by CheckpointLabelSandboxUID, which is always present.
	CheckpointLabelSandboxName = InternalPrefix + "sandbox-name"
	// CheckpointLabelSandboxUID is the checkpointed sandbox's metadata.uid. A UID
	// is always 36 characters of [0-9a-f-] and therefore always a valid label
	// value, so unlike CheckpointLabelSandboxName it is written on every
	// Checkpoint. For a human-readable link to the sandbox, use spec.sandboxName
	// or spec.podName, which carry no length limit.
	CheckpointLabelSandboxUID = InternalPrefix + "sandbox-uid"

	// CheckpointLabelType is the checkpoint type label key
	CheckpointLabelType = InternalPrefix + "checkpoint-type"
	// CheckpointLabelID is the checkpoint ID label key
	CheckpointLabelID = InternalPrefix + "checkpoint-id"
	// CheckpointLabelAlias is the checkpoint alias, unique among Succeeded
	// checkpoints of the same owner and namespace outside replacement windows: a named
	// replacement creates its new checkpoint first and deletes the previous
	// holder afterwards, so two holders may coexist briefly. It is bounded by
	// label-value rules: at most 63 characters of alphanumeric with '-', '.'
	// and '_' allowed in the middle; writers must reject aliases that do not
	// fit.
	CheckpointLabelAlias = InternalPrefix + "checkpoint-alias"

	True  = "true"
	False = "false"
)

// IsPodIdentityLabel reports whether key is a controller-owned Pod identity
// label. The sandbox controller derives these values from the owning Sandbox
// when it creates the Pod, so a Pod template is never authoritative for them:
// a template can carry a stale or empty value (for example an unresolved
// sandbox name persisted by an older server on clone), and replaying it would
// point the Pod at another sandbox's identity.
func IsPodIdentityLabel(key string) bool {
	switch key {
	case LabelSandboxName, LabelSandboxUID:
		return true
	default:
		return false
	}
}
