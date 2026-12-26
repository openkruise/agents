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

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// CheckpointFinalizer is held by the node daemon that owns a checkpoint's
	// artifacts, and it carries their whole lifetime: the daemon removes the
	// directory and then drops this finalizer. It is the only finalizer on a
	// Checkpoint, and only the daemon removes it.
	//
	// A restored VM keeps the memory file mapped for its whole life, and on a
	// network filesystem a file removed by another node is not kept alive by
	// that mapping. While a Pod restored from the checkpoint may still read its
	// artifacts, the Sandbox controller records that claim in
	// AnnotationCheckpointRestorePod, and the daemon leaves both the artifacts
	// and this finalizer alone.
	CheckpointFinalizer = "agents.kruise.io/checkpoint"

	// CheckpointNodeLabel marks the nodes that run the sandbox daemon. In
	// shared storage mode it also asserts that the node mounts the shared
	// checkpoint root, so a restore Pod is only scheduled onto such nodes.
	CheckpointNodeLabel = "agents.kruise.io/checkpoint"

	CheckpointPersistentContentPodInfo    = "podInfo"
	CheckpointPersistentContentMemory     = "memory"
	CheckpointPersistentContentFilesystem = "filesystem"
	CheckpointPersistentContentGPUMemory  = "gpuMemory"
)

// Legacy checkpoint type label values used by v0.5.22 and earlier.
// These exist solely for backward compatibility during controller upgrade:
// the old controller used "pod-info" (with hyphen) and "upgrade" as label
// values, while the new controller derives labels from PersistentContents
// ("podInfo", "filesystem").
// TODO(legacy-compat): remove once all v0.5.22 checkpoints are garbage collected.
const (
	LegacyCheckpointTypePodInfo = "pod-info"
	LegacyCheckpointTypeUpgrade = "upgrade"
)

// IsPodInfoOnly returns true when PersistentContents contains only podInfo,
// meaning the checkpoint records pod template delta without dumping any
// container state. Such checkpoints skip the finalizer and succeed
// immediately in the checkpoint controller.
func IsPodInfoOnly(contents []string) bool {
	if len(contents) != 1 {
		return false
	}
	return contents[0] == CheckpointPersistentContentPodInfo
}

// ContainsPodInfo returns true when PersistentContents includes podInfo,
// meaning the checkpoint records (or will record) pod template delta.
func ContainsPodInfo(contents []string) bool {
	for _, c := range contents {
		if c == CheckpointPersistentContentPodInfo {
			return true
		}
	}
	return false
}

// LegacyCheckpointLabel returns the v0.5.22 label value for the given new
// checkpoint type label, or empty if there is no legacy equivalent. Used
// during controller upgrade to find existing checkpoints created by the old
// controller before falling back to creating a new one.
// TODO(legacy-compat): remove once all v0.5.22 checkpoints are garbage collected.
func LegacyCheckpointLabel(label string) string {
	switch label {
	case CheckpointPersistentContentPodInfo:
		return LegacyCheckpointTypePodInfo
	case CheckpointPersistentContentFilesystem:
		return LegacyCheckpointTypeUpgrade
	}
	return ""
}

// IsPodInfoOnlyCheckpoint returns true for a checkpoint that only records pod
// template delta (no container state dump). This includes new checkpoints with
// PersistentContents=["podInfo"], and legacy v0.5.22 pod-info checkpoints that
// carry the old "pod-info" label and have no PersistentContents set.
// TODO(legacy-compat): remove legacy branch after v0.5.22 checkpoints are GC'd.
func IsPodInfoOnlyCheckpoint(cp *Checkpoint) bool {
	if IsPodInfoOnly(cp.Spec.PersistentContents) {
		return true
	}
	// Legacy: v0.5.22 pod-info checkpoints have no PersistentContents
	// and carry the old "pod-info" label.
	return len(cp.Spec.PersistentContents) == 0 &&
		cp.Labels[CheckpointLabelType] == LegacyCheckpointTypePodInfo
}

// IsPodInfoCheckpoint returns true for any checkpoint that records pod
// template delta, including legacy v0.5.22 pod-info checkpoints. Unlike
// IsPodInfoOnlyCheckpoint, this also matches checkpoints whose contents
// combine podInfo with other contents.
// TODO(legacy-compat): remove legacy branch after v0.5.22 checkpoints are GC'd.
func IsPodInfoCheckpoint(cp *Checkpoint) bool {
	if ContainsPodInfo(cp.Spec.PersistentContents) {
		return true
	}
	// Legacy: v0.5.22 pod-info checkpoints have no PersistentContents
	// and carry the old "pod-info" label.
	return len(cp.Spec.PersistentContents) == 0 &&
		cp.Labels[CheckpointLabelType] == LegacyCheckpointTypePodInfo
}

// CheckpointSpec defines the desired state of Checkpoint
type CheckpointSpec struct {
	// SandboxName is checkpoint sandboxName.
	// +kubebuilder:validation:Optional
	SandboxName *string `json:"sandboxName,omitempty"`

	// PodName is checkpoint podName.
	// +kubebuilder:validation:Optional
	PodName *string `json:"podName,omitempty"`

	// Containers lists the names of containers to checkpoint.
	// An empty list means all eligible containers in the Pod.
	// +kubebuilder:validation:Optional
	// +listType=set
	Containers []string `json:"containers,omitempty"`

	// KeepRunning indicates whether the pod remains in the Running state after passing the checkpoint.
	// Default is true.
	// +kubebuilder:validation:Optional
	KeepRunning *bool `json:"keepRunning,omitempty"`

	// PersistentContents indicates resume pod with persistent content, Enum: podInfo, memory, filesystem, gpuMemory
	// +kubebuilder:validation:Optional
	// +listType=atomic
	PersistentContents []string `json:"persistentContents,omitempty"`

	// +kubebuilder:validation:Optional
	// valid format: 30s, 30m, 30d
	TtlAfterFinished *string `json:"ttlAfterFinished,omitempty"`
}

// CheckpointStatus defines the observed state of Checkpoint.
type CheckpointStatus struct {
	// observedGeneration is the most recent generation observed for this Checkpoint. It corresponds to the
	// Checkpoint's generation, which is updated on mutation by the API Server.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Checkpoint Phase
	Phase CheckpointPhase `json:"phase,omitempty"`

	// message
	Message string `json:"message,omitempty"`

	// NodeName is the node that ran the dump and holds the artifacts. It is
	// recorded for every backend, so a shared-storage checkpoint still says
	// which node produced it after its location is republished as Remote.
	// +optional
	NodeName string `json:"nodeName,omitempty"`

	// checkpoint-id
	CheckpointId string `json:"checkpointId,omitempty"`

	// CheckpointLocation describes where the checkpoint artifacts are stored.
	// +kubebuilder:validation:Optional
	CheckpointLocation *CheckpointSource `json:"checkpointLocation,omitempty"`

	// CompletionTime is checkpoint completed time, and phase is Succeeded or Failed.
	// +kubebuilder:validation:Optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`

	// PodTemplateDelta stores a Strategic Merge Patch that captures the delta between
	// the running Pod at pause time and the base Pod generated from sandbox.spec.template
	// + runtime injection. Applied at resume time to reconstruct the Pod faithfully.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	PodTemplateDelta runtime.RawExtension `json:"podTemplateDelta,omitempty"`

	// SandboxTemplateDelta stores configuration differences between the source Sandbox
	// and the fixed SandboxTemplate. It is applied only when SandboxClaim constructs
	// a new Sandbox CR, not during normal resume.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	SandboxTemplateDelta runtime.RawExtension `json:"sandboxTemplateDelta,omitempty"`

	// SandboxTemplateName and SandboxTemplateUID identify the fixed recovery template for this snapshot.
	// +optional
	SandboxTemplateName string `json:"sandboxTemplateName,omitempty"`
	// +optional
	SandboxTemplateUID types.UID `json:"sandboxTemplateUID,omitempty"`

	// ContainerImages records the resolved image reference and config digest of
	// each checkpointed container, so an operator can tell which images a
	// checkpoint was taken from. It is a record, not a restore prerequisite:
	// nothing here pulls an image or gates a restore.
	// ImageRef is the pullable repo-digest reference (CRI ContainerStatus.ImageRef);
	// ImageID is the platform-specific config digest.
	// +optional
	ContainerImages []ContainerImage `json:"containerImages,omitempty"`

	// Conditions represent the latest available observations of the checkpoint.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// ContainerImage identifies the image a checkpointed container was running.
type ContainerImage struct {
	// Name is the container name, matching CheckpointSpec.Containers.
	Name string `json:"name"`

	// ImageRef is the pullable repo-digest reference (name@sha256:...), from CRI
	// ContainerStatus.ImageRef. Recorded for provenance; nothing pulls it.
	// +optional
	ImageRef string `json:"imageRef,omitempty"`

	// ImageID is the platform-specific image config digest, from CRI ContainerStatus.ImageID.
	// +optional
	ImageID string `json:"imageID,omitempty"`
}

// CheckpointSource describes the storage backend containing checkpoint artifacts.
// It is a discriminated union keyed by Type so additional backends can be added
// without changing existing representations.
// +kubebuilder:validation:XValidation:rule="self.type != 'Remote' || has(self.remote)",message="remote must be set when type is Remote"
// +kubebuilder:validation:XValidation:rule="self.type != 'NodeLocal' || has(self.nodeLocal)",message="nodeLocal must be set when type is NodeLocal"
// +kubebuilder:validation:XValidation:rule="self.type == 'Remote' || !has(self.remote)",message="remote may only be set when type is Remote"
// +kubebuilder:validation:XValidation:rule="self.type == 'NodeLocal' || !has(self.nodeLocal)",message="nodeLocal may only be set when type is NodeLocal"
type CheckpointSource struct {
	// Type identifies the checkpoint storage backend.
	// +kubebuilder:validation:Enum=Remote;NodeLocal
	Type CheckpointSourceType `json:"type"`

	// Remote locates checkpoint artifacts in remote storage.
	// +kubebuilder:validation:Optional
	Remote *RemoteCheckpointSource `json:"remote,omitempty"`

	// NodeLocal locates checkpoint artifacts on the local disk of a single node.
	// Such a checkpoint can only be restored on that node.
	// +kubebuilder:validation:Optional
	NodeLocal *NodeLocalCheckpointSource `json:"nodeLocal,omitempty"`
}

// CheckpointSourceType identifies a checkpoint storage backend.
// +enum
type CheckpointSourceType string

const (
	// CheckpointSourceTypeRemote stores checkpoint artifacts in remote storage.
	CheckpointSourceTypeRemote CheckpointSourceType = "Remote"
	// CheckpointSourceTypeNodeLocal stores checkpoint artifacts on the local disk
	// of the node that ran the source Pod.
	CheckpointSourceTypeNodeLocal CheckpointSourceType = "NodeLocal"
)

// RemoteCheckpointSource locates checkpoint artifacts in remote storage.
type RemoteCheckpointSource struct {
	// Endpoint identifies the remote storage root.
	// +kubebuilder:validation:MinLength=1
	Endpoint string `json:"endpoint"`

	// Path is the artifact path relative to Endpoint.
	// +kubebuilder:validation:MinLength=1
	Path string `json:"path"`
}

// NodeLocalCheckpointSource locates checkpoint artifacts on a node's local disk.
// The node is named by status.nodeName, not here, so the field stays meaningful
// for every backend once more are added.
type NodeLocalCheckpointSource struct {
	// Path locates the artifacts relative to the checkpoint root the node
	// daemon is configured with; it is not an absolute host path. The daemon
	// resolves it against its own root, and rejects a path that escapes it.
	// +kubebuilder:validation:MinLength=1
	Path string `json:"path"`
}

// CheckpointPhase is a label for the condition of a pod at the current time.
// +enum
type CheckpointPhase string

// These are the valid statuses of pods.
const (
	// CheckpointPending means the checkpoint has been accepted by the system.
	CheckpointPending     CheckpointPhase = "Pending"
	CheckpointCreating    CheckpointPhase = "Creating"
	CheckpointSucceeded   CheckpointPhase = "Succeeded"
	CheckpointFailed      CheckpointPhase = "Failed"
	CheckpointTerminating CheckpointPhase = "Terminating"
)

// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:resource:path=checkpoints,shortName={cp},singular=checkpoint
// +kubebuilder:printcolumn:name="Status",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// Checkpoint is the Schema for the Checkpoints API
type Checkpoint struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec defines the desired state of Checkpoint
	// +required
	Spec CheckpointSpec `json:"spec"`

	// status defines the observed state of Checkpoint
	// +optional
	Status CheckpointStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// CheckpointList contains a list of Checkpoint
type CheckpointList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Checkpoint `json:"items"`
}

var CheckpointControllerKind = GroupVersion.WithKind("Checkpoint")

func init() {
	SchemeBuilder.Register(&Checkpoint{}, &CheckpointList{})
}
