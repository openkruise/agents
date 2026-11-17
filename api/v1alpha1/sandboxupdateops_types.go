/*
Copyright 2025.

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
	"k8s.io/apimachinery/pkg/util/intstr"
)

// SandboxUpdateOpsSpec defines the desired state of SandboxUpdateOps
type SandboxUpdateOpsSpec struct {
	// Selector selects the target sandboxes to update by label.
	// +required
	Selector *metav1.LabelSelector `json:"selector"`

	// UpdateStrategy defines the strategy for the batch update.
	// +optional
	UpdateStrategy SandboxUpdateOpsStrategy `json:"updateStrategy,omitempty"`

	// Patch defines the changes to apply to each selected sandbox's template.
	// The patch is applied as a Strategic Merge Patch on the sandbox's PodTemplateSpec.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	Patch runtime.RawExtension `json:"patch,omitempty"`

	// Lifecycle defines lifecycle hooks to set on each sandbox. Specified
	// prePause / postResume hooks replace the sandbox's fields; unset ones are
	// preserved. Without a template patch or upgrade hooks, pause/resume hooks
	// update configuration only, preserving the upgrade policy and hooks.
	// Nonempty patches already matching an unclaimed Running or Paused sandbox
	// update hooks without Pod replacement; matching targets are skipped from
	// replica counters. Upgrading sandboxes retain recovery and accounting.
	// Except for pause/resume-only requests, preUpgrade / postUpgrade are
	// replaced, clearing either upgrade hook when it is not specified.
	// +optional
	Lifecycle *SandboxLifecycle `json:"lifecycle,omitempty"`

	// Paused indicates whether the update operation is paused.
	// +optional
	Paused bool `json:"paused,omitempty"`

	// StateFilter specifies which sandbox states are eligible as upgrade
	// candidates. When empty, defaults to [Running].
	// Upgrading sandboxes are always tracked regardless of this field, as they
	// represent in-progress upgrades owned by this ops.
	// +optional
	StateFilter *UpgradeStateFilter `json:"stateFilter,omitempty"`
}

// UpgradeStateFilter defines criteria for selecting sandboxes as upgrade
// candidates.
type UpgradeStateFilter struct {
	// States specifies which sandbox phases are eligible as upgrade candidates.
	// When empty, defaults to [Running].
	// Supported values: Running, Paused.
	// +optional
	// +kubebuilder:validation:items:Enum=Running;Paused
	// +listType=set
	States []SandboxPhase `json:"states,omitempty"`
}

// SandboxUpdateOpsStrategyType defines the type of update strategy.
type SandboxUpdateOpsStrategyType string

const (
	// SandboxUpdateOpsStrategyRecreate means sandboxes will be updated by recreating the pod.
	// This is the default strategy.
	SandboxUpdateOpsStrategyRecreate SandboxUpdateOpsStrategyType = "Recreate"

	// SandboxUpdateOpsStrategyCheckpointRestore means sandboxes will be updated by
	// checkpointing the pod, deleting it, and restoring from the checkpoint.
	// This preserves the writable layer of containers whose image is unchanged.
	SandboxUpdateOpsStrategyCheckpointRestore SandboxUpdateOpsStrategyType = "CheckpointRestore"

	// SandboxUpdateOpsStrategyInplaceUpdate means sandboxes will be updated in place
	// without recreating the pod. Only container images, resources, and pod template
	// metadata (labels/annotations) may be changed by the patch.
	SandboxUpdateOpsStrategyInplaceUpdate SandboxUpdateOpsStrategyType = "InplaceUpdate"

	// SandboxUpdateOpsStrategyInstallerUpdate means sandboxes will be updated by
	// injecting an ephemeral installer container into the running Pod. The installer
	// writes new content into the target container's filesystem through /proc/1/root,
	// so the Pod is not replaced and the target container's writable layer is preserved.
	// Container images must not be modified under this strategy.
	SandboxUpdateOpsStrategyInstallerUpdate SandboxUpdateOpsStrategyType = "InstallerUpdate"
)

// SandboxUpdateOpsStrategy defines the strategy for batch sandbox updates.
// +kubebuilder:validation:XValidation:rule="!has(self.type) || self.type != 'InstallerUpdate' || has(self.patchVersion)",message="patchVersion is required when type is InstallerUpdate"
type SandboxUpdateOpsStrategy struct {
	// Type specifies the update strategy type.
	// When empty, defaults to Recreate.
	// Supported values: Recreate, CheckpointRestore, InplaceUpdate, InstallerUpdate.
	// +kubebuilder:validation:Enum=Recreate;CheckpointRestore;InplaceUpdate;InstallerUpdate
	// +optional
	Type SandboxUpdateOpsStrategyType `json:"type,omitempty"`

	// MaxUnavailable is the maximum number of sandboxes that can be upgrading at the same time.
	// Value can be an absolute number (e.g., 5) or a percentage of total sandboxes (e.g., 10%).
	// +optional
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`

	// PatchVersion is the user-defined installer payload version copied to each
	// sandbox's upgrade policy. It must be a nonempty Kubernetes label value.
	// Required for InstallerUpdate; ignored by other strategies. Immutable.
	// Reuse a version only for the same payload; a new attempt needs a new version.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="patchVersion is immutable"
	PatchVersion string `json:"patchVersion,omitempty"`

	// Installer configures the ephemeral container injected into each selected
	// sandbox. Required when Type is InstallerUpdate, forbidden otherwise.
	// +optional
	Installer *InstallerSpec `json:"installer,omitempty"`
}

// SandboxUpdateOpsPhase represents the phase of a SandboxUpdateOps.
// +enum
type SandboxUpdateOpsPhase string

const (
	// SandboxUpdateOpsPending means the update operation has been created but not started.
	SandboxUpdateOpsPending SandboxUpdateOpsPhase = "Pending"
	// SandboxUpdateOpsUpdating means the update operation is in progress.
	SandboxUpdateOpsUpdating SandboxUpdateOpsPhase = "Updating"
	// SandboxUpdateOpsCompleted means all target sandboxes have been successfully updated.
	SandboxUpdateOpsCompleted SandboxUpdateOpsPhase = "Completed"
	// SandboxUpdateOpsFailed means the update operation has encountered failures.
	SandboxUpdateOpsFailed SandboxUpdateOpsPhase = "Failed"
)

// SandboxUpdateOpsStatus defines the observed state of SandboxUpdateOps
type SandboxUpdateOpsStatus struct {
	// ObservedGeneration is the most recent generation observed.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase is the current phase of the update operation.
	Phase SandboxUpdateOpsPhase `json:"phase,omitempty"`

	// Replicas is the total number of sandboxes selected for update.
	Replicas int32 `json:"replicas"`

	// UpdatedReplicas is the number of sandboxes that have been successfully updated.
	UpdatedReplicas int32 `json:"updatedReplicas"`

	// FailedReplicas is the number of sandboxes that failed to update.
	FailedReplicas int32 `json:"failedReplicas"`

	// UpdatingReplicas is the number of sandboxes currently being updated.
	UpdatingReplicas int32 `json:"updatingReplicas"`

	// Conditions represents the latest available observations.
	// +listType=map
	// +listMapKey=type
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=sandboxupdateops,shortName={suo},singular=sandboxupdateops
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Total",type="integer",JSONPath=".status.replicas"
// +kubebuilder:printcolumn:name="Updated",type="integer",JSONPath=".status.updatedReplicas"
// +kubebuilder:printcolumn:name="Updating",type="integer",JSONPath=".status.updatingReplicas"
// +kubebuilder:printcolumn:name="Failed",type="integer",JSONPath=".status.failedReplicas"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// SandboxUpdateOps is the Schema for batch sandbox update operations.
type SandboxUpdateOps struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// Spec defines the desired update operation.
	// +required
	Spec SandboxUpdateOpsSpec `json:"spec"`

	// Status defines the observed state.
	// +optional
	Status SandboxUpdateOpsStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true
// SandboxUpdateOpsList contains a list of SandboxUpdateOps
type SandboxUpdateOpsList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SandboxUpdateOps `json:"items"`
}

func init() {
	SchemeBuilder.Register(&SandboxUpdateOps{}, &SandboxUpdateOpsList{})
}
