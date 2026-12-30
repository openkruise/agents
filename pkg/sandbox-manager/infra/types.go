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

	"github.com/openkruise/agents/pkg/sandboxresource"
	"github.com/openkruise/agents/pkg/templatebuild"
	"github.com/openkruise/agents/pkg/utils/timeout"
)

type TemplateBuild struct {
	Namespace string
	Name      string
	BuildID   string
	// UID identifies this Build instance for conditional deletion.
	UID   string
	State templatebuild.State
	// Deliverable reflects the backend's published-build eligibility check.
	Deliverable bool
	Message     string
	// LastTransitionTime is the timestamp of the observed build condition.
	LastTransitionTime time.Time
	// Deleting reports that deletion has been requested.
	Deleting  bool
	CreatedAt time.Time
	// FinishedAt is the terminal BuildReady condition transition time;
	// nil while the Build is unfinished or no transition is recorded.
	FinishedAt *time.Time
	Resources  []sandboxresource.ResourceUnit
	// Tags maps each explicit tag to the time it was assigned to this Build.
	Tags map[string]time.Time
}

type OpenKruiseTemplateBuildOptions struct {
	Runtimes            []string
	AccelerateArtifacts bool
}

type CreateTemplateBuildOptions struct {
	Namespace  string
	Name       string
	BuildID    string
	CPUCount   int64
	MemoryMB   int64
	Tags       []string
	OpenKruise OpenKruiseTemplateBuildOptions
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
	Name       string
	BuildID    string
	Image      string
	Steps      []templatebuild.Step
	OpenKruise OpenKruiseTemplateBuildOptions
}

// TemplateBuildGroup summarizes visible Builds for one namespace and template name.
// Build holds the selection, which defaults to the newest deliverable Build
// or the latest attempt if none are deliverable. LatestBuild tracks progress
// and CreatedAt records the earliest visible Build time.
type TemplateBuildGroup struct {
	Build       TemplateBuild
	LatestBuild TemplateBuild
	CreatedAt   time.Time
	BuildCount  int
	// Builds contains the visible history for a single-name lookup.
	Builds []TemplateBuild
}

// TemplateDefinition contains business metadata and a Pod-style v1 workload
// document (including claims and Sandbox policies). Adapters validate the
// document against their supported fields before writing anything.
type TemplateDefinition struct {
	Labels, Annotations map[string]string
	PodWorkloadV1       []byte
}

type CreateTemplateOptions struct {
	Namespace, Name, BuildID string
	Definition               TemplateDefinition
}

// TemplateInfo describes a template without exposing the backend workload.
type TemplateInfo struct {
	Namespace   string
	Name        string
	Resources   []sandboxresource.ResourceUnit
	CreatedAt   time.Time
	Terminating bool
	// State tracks the latest attempt. An older definition may remain deliverable.
	State       templatebuild.State
	Message     string
	Deliverable bool
	UpdatedAt   time.Time
	// Catalog is present for backends with independent Build versions.
	Catalog *TemplateBuildGroup
	// Revisions maps opaque backend IDs to deletion preconditions on detail reads only.
	Revisions map[string]string
}

type GetTemplateOptions struct {
	Namespace, Name string
	// NoWait selects only currently visible revisions, even on an empty lookup.
	NoWait bool
}

type DeleteTemplateOptions struct {
	Namespace, Name string
	Revisions       map[string]string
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

// OpenKruiseCreateOptions carries OpenKruise-specific creation choices.
// Only the OpenKruise implementation reads them.
type OpenKruiseCreateOptions struct {
	// Only checkpoint restores support explicit names.
	Name          string
	GenerateName  string
	InplaceUpdate *InplaceUpdateOptions
	// CreateOnNoStock creates an instance from the template when no stock is
	// available. Nil means enabled, matching the published default.
	CreateOnNoStock *bool
	// ReturnSandboxIP opts the new instance into returning its IP.
	ReturnSandboxIP bool
	// ReserveFailedSandboxFor controls OpenKruise failed-instance handling for
	// this attempt. Nil adopts the backend default.
	//   nil                         — backend default
	//   negative                    — retain without adding a deadline
	//   positive                    — reserve for that duration, then delete
	//   zero                        — delete immediately
	ReserveFailedSandboxFor *time.Duration `json:"reserveFailedSandboxFor"`
	// Labels propagates user labels onto the Sandbox CR and its Pod template.
	// It is the OpenKruise labels feature; Metadata instead carries neutral
	// user key/value data. Nil means no labels.
	Labels          map[string]string
	SecurityProfile *SecurityProfileOptions `json:"-"`
}

// CreateSandboxOptions describes one creation request. The backend resolves
// Source within the caller's scope and keeps the selected Build private.
type CreateSandboxOptions struct {
	// Namespace scopes source lookup in the selected backend.
	Namespace string
	User      string
	Source    string
	// Admission optionally reserves quota before persistence.
	Admission *sandboxresource.SandboxAdmission `json:"-"`
	// Metadata carries user-visible key/value data propagated to the instance.
	// The implementation maps it onto its own backend storage; callers never
	// receive a mutable backend object. Protected identity and credential keys
	// are rejected by the implementation.
	Metadata map[string]string     `json:"-"`
	Network  *SandboxNetworkConfig `json:"-"`
	// Lifecycle carries timeout, retention and wake policy for this request.
	Lifecycle LifecycleOptions
	// InitRuntime initializes the agent runtime. Nil skips initialization for templates. User snapshots restore their own settings.
	InitRuntime *InitRuntimeOptions `json:"-"`
	// AccessToken is persisted even when runtime initialization is skipped.
	AccessToken string `json:"-"`
	// MemoryPersistence overrides memory persistence; nil inherits the source.
	MemoryPersistence *bool
	// Mounts requests volume mounts. Nil means none.
	Mounts []MountConfig `json:"-"`
	// CreateTimeout bounds delivery after source resolution.
	CreateTimeout time.Duration
	// WaitReadyTimeout bounds the ready wait.
	WaitReadyTimeout time.Duration
	// GenerateID supplies a fresh public ID for each persistence attempt.
	// When nil, the backend determines the final ID.
	GenerateID func() (string, error) `json:"-"`
	// OpenKruise carries OpenKruise-specific choices.
	OpenKruise OpenKruiseCreateOptions
	// TrafficAccessTokenValidity is Manager-owned issuance policy.
	TrafficAccessTokenValidity time.Duration
}

type CreateCheckpointOptions struct {
	KeepRunning        *bool         `json:"keepRunning,omitempty"`
	TTL                *string       `json:"TTL,omitempty"`
	PersistentContents []string      `json:"persistentMemory"`
	WaitSuccessTimeout time.Duration `json:"waitSuccessTimeout"`
}
