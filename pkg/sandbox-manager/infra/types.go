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

package infra

import (
	"time"

	claim "github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/templatebuild"
	"github.com/openkruise/agents/pkg/utils/timeout"
)

// The neutral claim metrics and admission types are defined once in
// pkg/lifecycle/claim so the claim engine and the independent Sandbox
// controller can share them without depending on sandbox-manager. These aliases
// keep the established infra.* names for sandbox-manager callers.
type (
	SandboxAdmission      = claim.SandboxAdmission
	ClaimMetrics          = claim.Metrics
	PickSandboxFailure    = claim.PickSandboxFailure
	LockType              = claim.LockType
	SandboxCreationResult = claim.SandboxCreationResult
)

const (
	SandboxAdmissionReleaseTimeout = claim.SandboxAdmissionReleaseTimeout
	LockTypeCreate                 = claim.LockTypeCreate
	LockTypeUpdate                 = claim.LockTypeUpdate
	LockTypeSpeculate              = claim.LockTypeSpeculate
)

// TemplateInfo is the neutral template view used by the management API. It
// carries business values only; backend objects stay inside the implementation.
type TemplateInfo struct {
	Namespace   string
	Name        string
	CPUMilli    int64
	MemoryMB    int64
	DiskSizeMB  int64
	CreatedAt   time.Time
	Terminating bool
}

type SaveTimeoutOptions struct {
	Timeout         timeout.Options
	PausedRetention *string
}

// SandboxTimeoutOffsets describes lifecycle deadlines relative to each backend
// attempt. A nil offset clears its deadline. Negative offsets are invalid.
// A zero offset places the deadline at its anchor.
type SandboxTimeoutOffsets struct {
	// PauseAfter is relative to the start of the attempt.
	PauseAfter *time.Duration
	// ShutdownAfter is relative to the normalized pause deadline when PauseAfter
	// is set, or to the start of the attempt otherwise.
	ShutdownAfter *time.Duration
}

// InitRuntimeOptions configures the runtime initialization handshake. It
// carries only the neutral initialization inputs; the read/refresh policy
// before a runtime retry stays with the executing process.
type InitRuntimeOptions struct {
	EnvVars map[string]string
}

// InplaceUpdateOptions overrides the OpenKruise template image or resources.
// Resource values are exact canonical quantity strings.
type InplaceUpdateOptions struct {
	Image    string
	Requests map[string]string
	Limits   map[string]string
}

// MountConfig identifies a volume by its backend ID. The backend interprets
// Attributes and prepares the mount.
type MountConfig struct {
	MountID    string
	VolumeID   string
	MountPath  string
	SubPath    string
	ReadOnly   bool
	Attributes map[string]string
}

// LifecycleOptions specifies the deadlines and wake policy of a new delivery.
// Nil RelativeTimeout inherits template deadlines. An empty pair clears both.
type LifecycleOptions struct {
	RelativeTimeout *SandboxTimeoutOffsets
	PausedRetention *string
	// A traffic wake re-arms auto-pause only when PauseAfter is set and positive.
	WakeOnIngressTraffic bool
}

// OpenKruiseClaimOptions carries published OpenKruise-specific claim choices.
// Only the OpenKruise implementation reads them.
type OpenKruiseClaimOptions struct {
	InplaceUpdate *InplaceUpdateOptions
	// CreateOnNoStock creates an instance from the template when no stock is
	// available. Nil means enabled, matching the published default.
	CreateOnNoStock *bool
	// ReserveFailedSandboxFor controls OpenKruise failed-instance handling for
	// this attempt. Nil adopts the backend default.
	//   nil                         — backend default
	//   negative                    — reserve forever
	//   positive                    — reserve for that duration, then delete
	//   zero                        — delete immediately
	ReserveFailedSandboxFor *time.Duration `json:"reserveFailedSandboxFor"`
	// Labels propagates user labels onto the Sandbox CR and its Pod template.
	// It is the OpenKruise labels feature; Metadata instead carries neutral
	// user key/value data. Nil means no labels.
	Labels          map[string]string
	SecurityProfile *SecurityProfileOptions `json:"-"`
}

// ClaimSandboxOptions is the declarative claim input. It describes goals and
// constraints only; the backend never passes a candidate to the caller.
type ClaimSandboxOptions struct {
	Namespace string
	// ControlPlaneSource identifies the control plane handling this claim for
	// operation metrics. The caller that owns the operation sets this value.
	ControlPlaneSource string
	// User specifies the owner of the sandbox. Required.
	User string
	// Template specifies the template name to claim from. Required.
	Template string
	// TemplateBuild cold-starts a resolved static Build instead of using a pool.
	TemplateBuild *TemplateBuild `json:"-"`
	// Admission optionally reserves quota before persistence.
	Admission *SandboxAdmission `json:"-"`
	// Metadata carries user-visible key/value data propagated to the instance.
	// The implementation maps it onto its own backend storage; callers never
	// receive a mutable backend object. Protected identity and credential keys
	// are rejected by the implementation.
	Metadata map[string]string     `json:"-"`
	Network  *SandboxNetworkConfig `json:"-"`
	// ReturnSandboxIP asks the backend to record that the caller wants the new instance's IP.
	ReturnSandboxIP bool
	// Lifecycle carries timeout, retention and wake policy for this request.
	Lifecycle LifecycleOptions
	// InitRuntime initializes the agent runtime. Nil skips initialization.
	InitRuntime *InitRuntimeOptions `json:"-"`
	// AccessToken is persisted even when runtime initialization is skipped.
	AccessToken string `json:"-"`
	// MemoryPersistence overrides memory persistence; nil inherits the source.
	MemoryPersistence *bool
	// Mounts requests volume mounts. Nil means none.
	Mounts []MountConfig `json:"-"`
	// UserNamespace is the caller's team namespace, independent of Namespace
	// (which may follow the template or checkpoint). It scopes caller-owned
	// checks such as volume-mount authorization; an empty value fails closed
	// for requested or restored mounts.
	UserNamespace string
	// ClaimTimeout bounds claim attempts and retries after request preparation.
	ClaimTimeout time.Duration
	// WaitReadyTimeout bounds the ready wait.
	WaitReadyTimeout time.Duration
	// GenerateID supplies a fresh public ID for each persistence attempt.
	// When nil, the backend determines the final ID.
	GenerateID func() (string, error) `json:"-"`
	// OpenKruise carries OpenKruise-specific choices.
	OpenKruise OpenKruiseClaimOptions
	// TrafficAccessTokenValidity is Manager-owned issuance policy.
	TrafficAccessTokenValidity time.Duration
}

// OpenKruiseCloneOptions carries published OpenKruise-specific clone choices.
// Name and GenerateName remain mutually exclusive; only Clone accepts them.
type OpenKruiseCloneOptions struct {
	Name         string
	GenerateName string
	// ReserveFailedSandboxFor mirrors OpenKruiseClaimOptions.
	ReserveFailedSandboxFor *time.Duration `json:"reserveFailedSandboxFor"`
	// Labels mirrors OpenKruiseClaimOptions.Labels.
	Labels          map[string]string
	SecurityProfile *SecurityProfileOptions `json:"-"`
}

// CloneSandboxOptions is the declarative clone input.
type CloneSandboxOptions struct {
	Namespace    string
	User         string
	CheckPointID string
	// TemplateBuild restores a captured Build using its resolved Version.
	TemplateBuild *TemplateBuild `json:"-"`
	// InitRuntime replaces the runtime initialization recorded by the checkpoint.
	InitRuntime *InitRuntimeOptions `json:"-"`
	// AccessToken is the token to persist with explicit runtime initialization.
	AccessToken string            `json:"-"`
	Admission   *SandboxAdmission `json:"-"`
	// ControlPlaneSource identifies the control plane handling this clone.
	ControlPlaneSource string
	// Metadata carries user-visible key/value data propagated to the instance.
	// The implementation maps it onto its own backend storage; callers never
	// receive a mutable backend object. Protected identity and credential keys
	// are rejected by the implementation.
	Metadata map[string]string     `json:"-"`
	Network  *SandboxNetworkConfig `json:"-"`
	// ReturnSandboxIP mirrors ClaimSandboxOptions.ReturnSandboxIP.
	ReturnSandboxIP bool
	// Lifecycle carries timeout, retention and wake policy for this request.
	Lifecycle LifecycleOptions
	// Mounts requests volume mounts. Nil means none.
	Mounts []MountConfig `json:"-"`
	// UserNamespace mirrors ClaimSandboxOptions.UserNamespace; it also scopes
	// mounts restored from the checkpoint.
	UserNamespace string
	// WaitReadyTimeout bounds the ready wait.
	WaitReadyTimeout time.Duration
	// CloneTimeout starts after request mount resolution and includes network policy preparation.
	CloneTimeout time.Duration
	// MemoryPersistence overrides memory persistence; nil inherits the
	// checkpoint/template value.
	MemoryPersistence *bool
	// GenerateID supplies a fresh public ID for each persistence attempt.
	// When nil, the backend determines the final ID.
	GenerateID func() (string, error) `json:"-"`
	// OpenKruise carries OpenKruise-specific choices.
	OpenKruise OpenKruiseCloneOptions
	// TrafficAccessTokenValidity is Manager-owned issuance policy.
	TrafficAccessTokenValidity time.Duration
}

// TemplateBuild identifies a resolved build without backend clients or callbacks.
type TemplateBuild struct {
	Namespace string
	// Name is the logical template name shared by independent Builds.
	Name    string
	BuildID string
	// UID distinguishes a Build from a later Build that reuses its ID.
	UID   string
	State templatebuild.State
	// Deliverable reflects the backend's published-build eligibility check.
	Deliverable bool
	Message     string
	// LastTransitionTime is the timestamp of the observed build condition.
	LastTransitionTime time.Time
	// CheckpointID restores a captured Build and is empty for a static definition.
	CheckpointID string
	// Deleting reports that deletion has been requested.
	Deleting bool
	// CreatedAt orders Build projections for catalogs.
	CreatedAt time.Time
	// FinishedAt is the terminal BuildReady condition transition time;
	// nil while the Build is unfinished or no transition is recorded.
	FinishedAt *time.Time
	// Resources is the build's declared envelope, projected by catalogs.
	Resources SandboxResource
	// ProjectionValid marks a Build whose Version can back a catalog entry.
	ProjectionValid bool
}

type CreateTemplateBuildOptions struct {
	Namespace string
	Name      string
	BuildID   string
	CPUCount  int64
	MemoryMB  int64
	Runtimes  []string
	// BuildSandboxID identifies the temporary worker when short IDs are enabled.
	BuildSandboxID string
}

type GetTemplateBuildOptions struct {
	Namespace string
	// Name, when set, must match the Build's template name.
	Name    string
	BuildID string
}

type SubmitTemplateBuildOptions struct {
	Namespace string
	// Name, when set, must match the Build's template name.
	Name                string
	BuildID             string
	Image               string
	Runtimes            []string
	Steps               []templatebuild.Step
	CaptureFilesystem   bool
	AccelerateArtifacts bool
}

// TemplateBuildCandidate carries the ordering and identity of a Build for delivery.
type TemplateBuildCandidate struct {
	BuildID     string
	UID         string
	CreatedAt   time.Time
	Deliverable bool
	// CheckpointID is set for deliverable captured Builds.
	CheckpointID string
}

type CreateCheckpointOptions struct {
	KeepRunning        *bool         `json:"keepRunning,omitempty"`
	TTL                *string       `json:"TTL,omitempty"`
	PersistentContents []string      `json:"persistentMemory"`
	WaitSuccessTimeout time.Duration `json:"waitSuccessTimeout"`
}

// CloneMetrics returns observed creation outcomes, including attempts that
// failed after creation, and the total request duration.
type CloneMetrics struct {
	CreationResults []SandboxCreationResult
	Total           time.Duration
}
