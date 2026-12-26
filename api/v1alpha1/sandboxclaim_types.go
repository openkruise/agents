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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SandboxClaimSpec defines the desired state of SandboxClaim
// +kubebuilder:validation:XValidation:rule="(has(self.templateName) && size(self.templateName) > 0) != (has(self.checkpointName) && size(self.checkpointName) > 0)",message="exactly one of templateName and checkpointName is required"
// +kubebuilder:validation:XValidation:rule="(has(self.checkpointName) ? self.checkpointName : \"\") == (has(oldSelf.checkpointName) ? oldSelf.checkpointName : \"\")",message="checkpointName is immutable"
type SandboxClaimSpec struct {
	// TemplateName specifies which SandboxSet pool to claim from
	// +optional
	TemplateName string `json:"templateName,omitempty"`

	// CheckpointName references a Checkpoint in the same namespace without using a warm pool.
	// +optional
	CheckpointName string `json:"checkpointName,omitempty"`

	// Replicas specifies how many sandboxes to claim (default: 1)
	// For batch claiming support
	// This field is immutable once set
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="replicas is immutable"
	Replicas *int32 `json:"replicas,omitempty"`

	// ShutdownTime specifies the absolute time when the sandbox should be shut down.
	// This is written to spec.shutdownTime on the Sandbox at claim time.
	// If either pauseTime or shutdownTime is set, both Sandbox deadline fields are
	// written from this Claim: a nil side clears that Sandbox field.
	// +optional
	ShutdownTime *metav1.Time `json:"shutdownTime,omitempty"`

	// PauseTime specifies the absolute time when the sandbox should be paused.
	// This is written to spec.pauseTime on the Sandbox at claim time.
	// If either pauseTime or shutdownTime is set, both Sandbox deadline fields are
	// written from this Claim: a nil side clears that Sandbox field.
	// +optional
	PauseTime *metav1.Time `json:"pauseTime,omitempty"`

	// AutoPausePolicy is copied onto the claimed Sandbox at claim time, replacing
	// any pool default. Probe-driven rules must name probes declared on the
	// target SandboxSet or in probes below. Omitted or nil leaves the Sandbox
	// autoPausePolicy unchanged.
	// +optional
	AutoPausePolicy *AutoPausePolicy `json:"autoPausePolicy,omitempty"`

	// Probes are merged by name onto the claimed Sandbox at claim time: a
	// probe with the same name replaces the pool version, and new names are
	// appended. Omitted or empty leaves the Sandbox probes unchanged. The merge
	// with the target SandboxSet must stay within 16 probes and pass SandboxSet
	// probe validation; otherwise the Claim completes with reason InvalidClaimSpec.
	// Candidate reuse, feature gates, and the virtual-kubelet recycle limit are
	// described in the SandboxClaim auto-pause proposal.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	Probes []Probe `json:"probes,omitempty"`

	// ClaimTimeout specifies the maximum duration to wait for claiming sandboxes
	// If the timeout is reached, the claim will be marked as Completed regardless of
	// whether all replicas were successfully claimed
	// +optional
	// +kubebuilder:default="1m"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1s')",message="claimTimeout must be at least 1 second"
	ClaimTimeout *metav1.Duration `json:"claimTimeout,omitempty"`

	// TTLAfterCompleted specifies the time to live after the claim reaches Completed phase
	// After this duration, the SandboxClaim will be automatically deleted.
	// Note: Only the SandboxClaim resource will be deleted; the claimed sandboxes will NOT be deleted
	// Set to a negative value (e.g., "-1s") to disable automatic deletion (never delete).
	// +optional
	// +kubebuilder:default="60m"
	TTLAfterCompleted *metav1.Duration `json:"ttlAfterCompleted,omitempty"`

	// Labels contains key-value pairs to be added as labels
	// to claimed Sandbox resources and synced to sandbox template labels.
	// +optional
	// +mapType=granular
	Labels map[string]string `json:"labels,omitempty"`

	// Annotations contains key-value pairs to be added as annotations
	// to claimed Sandbox resources
	// +optional
	// +mapType=granular
	Annotations map[string]string `json:"annotations,omitempty"`

	// EnvVars contains environment variables to be injected into the sandbox
	// These will be passed to the sandbox's init endpoint (envd) after claiming
	// Only applicable if the SandboxSet has envd enabled
	// +optional
	// +mapType=granular
	EnvVars map[string]string `json:"envVars,omitempty"`

	// Command overrides the main container command for the sandboxes claimed by
	// this SandboxClaim. The value is the complete argv and is executed directly
	// without a shell. It takes precedence over the wrapped template command.
	// Only valid when the target SandboxSet uses startupMode: Deferred.
	// This field is immutable once set.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="command is immutable"
	Command []string `json:"command,omitempty"`

	// InplaceUpdate allows to perform inplace update for sandbox while claiming
	// +optional
	InplaceUpdate *SandboxClaimInplaceUpdateOptions `json:"inplaceUpdate,omitempty"`

	// OnDemandMounts specifies the volumes to be mounted into the sandbox on demand,
	// at claim time, via CSI NodePublishVolume.
	// +optional
	// +patchMergeKey=mountPath
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=mountPath
	OnDemandMounts []CSIMountConfig `json:"onDemandMounts,omitempty" patchMergeKey:"mountPath" patchStrategy:"merge"`

	// DynamicVolumesMount specifies the dynamic volumes to be mounted into the sandbox.
	// If both are set, OnDemandMounts takes precedence.
	// +optional
	// +patchMergeKey=mountPath
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=mountPath
	// Deprecated: use OnDemandMounts instead. Will be removed in v1beta1.
	DynamicVolumesMount []CSIMountConfig `json:"dynamicVolumesMount,omitempty" patchMergeKey:"mountPath" patchStrategy:"merge"`

	// Runtimes - Runtime configuration for sandbox object
	// +optional
	// +listType=atomic
	Runtimes []RuntimeConfig `json:"runtimes,omitempty"`

	// Set ReserveFailedSandbox to true to reserve failed sandboxes
	// +optional
	ReserveFailedSandbox bool `json:"reserveFailedSandbox,omitempty"`

	// CreateOnNoStock allows to create new sandbox if no stock available
	// +optional
	// +kubebuilder:default=true
	CreateOnNoStock bool `json:"createOnNoStock"`

	// WaitReadyTimeout specifies the maximum duration for waiting claimed sandbox ready. Default: 30s.
	// A waiting happens when an inplace update happens, a new sandbox created, etc.
	// Format: duration string (e.g., "3h", "200s", "15m")
	// +optional
	// +kubebuilder:default="30s"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1s')",message="waitReadyTimeout must be at least 1 second"
	WaitReadyTimeout *metav1.Duration `json:"waitReadyTimeout,omitempty"`

	// SkipInitRuntime allows to skip init runtime for sandbox while claiming
	// +optional
	// +kubebuilder:default=false
	SkipInitRuntime bool `json:"skipInitRuntime,omitempty"`
}

type SandboxClaimInplaceUpdateOptions struct {
	// Image specifies the new image to update to.
	// +optional
	Image string `json:"image,omitempty"`

	// Resources specifies in-place resource update options.
	// +optional
	Resources *SandboxClaimInplaceUpdateResourcesOptions `json:"resources,omitempty"`
}

// SandboxClaimInplaceUpdateResourcesOptions specifies resources for in-place resize.
type SandboxClaimInplaceUpdateResourcesOptions struct {
	// Requests specifies the target resource requests for each container.
	// Only CPU and memory are supported; other resource names are rejected.
	// The container's original request must already be set; otherwise the value is ignored.
	// A request must not exceed the target limit of the same resource.
	// Memory may only be increased: a target lower than the container's current memory is rejected.
	// Memory resize may restart the container when the pod template declares
	// resizePolicy: {resourceName: memory, restartPolicy: RestartContainer}.
	// The new value must not change the Pod's QoS class; otherwise the claim will be rejected.
	// +optional
	Requests corev1.ResourceList `json:"requests,omitempty"`

	// Limits specifies the target resource limits for each container.
	// Only CPU and memory are supported; other resource names are rejected.
	// The container's original limit must already be set; otherwise the value is ignored.
	// A limit must not be lower than the target request of the same resource.
	// Memory may only be increased: a target lower than the container's current memory is rejected.
	// Memory resize may restart the container when the pod template declares
	// resizePolicy: {resourceName: memory, restartPolicy: RestartContainer}.
	// The new value must not change the Pod's QoS class; otherwise the claim will be rejected.
	// +optional
	Limits corev1.ResourceList `json:"limits,omitempty"`
}

// SandboxClaimStatus defines the observed state of SandboxClaim
type SandboxClaimStatus struct {
	// ObservedGeneration is the most recent generation observed
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase represents the current phase of the claim
	// Claiming: In the process of claiming sandboxes
	// Completed: Claim process finished (either all replicas claimed or timeout reached)
	// +optional
	Phase SandboxClaimPhase `json:"phase,omitempty"`

	// Message provides human-readable details about the current phase
	// +optional
	Message string `json:"message,omitempty"`

	// ClaimedReplicas indicates how many sandboxes are currently claimed (total)
	// This is determined by querying sandboxes with matching ownerReference
	// Only updated during Pending and Claiming phases
	// +optional
	ClaimedReplicas int32 `json:"claimedReplicas"`

	// ClaimStartTime is the timestamp when claiming started
	// Used for calculating timeout
	// +optional
	ClaimStartTime *metav1.Time `json:"claimStartTime,omitempty"`

	// CompletionTime is the timestamp when the claim reached Completed phase
	// Used for TTL calculation
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`

	// Conditions represent the current state of the SandboxClaim
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// SandboxClaimPhase defines the phase of SandboxClaim
// +enum
type SandboxClaimPhase string

const (
	SandboxClaimPhaseClaiming  SandboxClaimPhase = "Claiming"
	SandboxClaimPhaseCompleted SandboxClaimPhase = "Completed"
)

// SandboxClaimConditionType defines condition types
type SandboxClaimConditionType string

const (
	// SandboxClaimConditionCompleted indicates if the claim is completed
	SandboxClaimConditionCompleted SandboxClaimConditionType = "Completed"
	// SandboxClaimConditionTimedOut indicates if the claim has timed out
	SandboxClaimConditionTimedOut SandboxClaimConditionType = "TimedOut"
)

// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=sandboxclaims,shortName={sbc},singular=sandboxclaim
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Template",type="string",JSONPath=".spec.templateName"
// +kubebuilder:printcolumn:name="Desired",type="integer",JSONPath=".spec.replicas"
// +kubebuilder:printcolumn:name="Claimed",type="integer",JSONPath=".status.claimedReplicas"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// SandboxClaim is the Schema for the sandboxclaims API
type SandboxClaim struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec defines the desired state of SandboxClaim
	// +required
	Spec SandboxClaimSpec `json:"spec"`

	// status defines the observed state of SandboxClaim
	// +optional
	Status SandboxClaimStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// SandboxClaimList contains a list of SandboxClaim
type SandboxClaimList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SandboxClaim `json:"items"`
}

func init() {
	SchemeBuilder.Register(&SandboxClaim{}, &SandboxClaimList{})
}
