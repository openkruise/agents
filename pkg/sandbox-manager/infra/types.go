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

	"golang.org/x/time/rate"

	claim "github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/utils/runtime"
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
	Timeout          timeout.Options
	ExtraAnnotations map[string]string
}

// ClaimSandboxOptions adds the resolved Build and network policy to the shared claim options.
// Its Modifier takes a claim.Handle for mutations in the shared claim flow.
type ClaimSandboxOptions struct {
	claim.Options
	// TemplateBuild cold-starts a static Ready Build instead of using a pool.
	TemplateBuild *TemplateBuild         `json:"-"`
	Network       *SandboxNetworkOptions `json:"-"`
}

type CloneSandboxOptions struct {
	Namespace        string                       `json:"namespace,omitempty"`
	User             string                       `json:"user"`
	CheckPointID     string                       `json:"checkPointID"`
	Admission        *SandboxAdmission            `json:"-"`
	WaitReadyTimeout time.Duration                `json:"waitReadyTimeout"`
	CloneTimeout     time.Duration                `json:"cloneTimeout"`
	CSIMount         *config.CSIMountOptions      `json:"CSIMount"`
	Modifier         func(sbx claim.Handle) error `json:"-"`
	Network          *SandboxNetworkOptions       `json:"-"`
	CreateLimiter    *rate.Limiter                `json:"-"`
	// MemoryPersistence overrides memory persistence for this Sandbox; nil inherits its current setting.
	MemoryPersistence *bool `json:"memoryPersistence,omitempty"`
	// See ReserveFailedSandboxFor on ClaimSandboxOptions.
	ReserveFailedSandboxFor *time.Duration `json:"reserveFailedSandboxFor"`
	// Name sets ObjectMeta.Name on the cloned sandbox (exact name).
	// Mutually exclusive with GenerateName.
	Name string `json:"name,omitempty"`
	// GenerateName sets ObjectMeta.GenerateName on the cloned sandbox (prefix).
	// Mutually exclusive with Name.
	GenerateName string `json:"generateName,omitempty"`
	// RuntimeTLSBundle is the client TLS bundle used to reach a TLS-capable
	// agent-runtime during clone post-processing (re-init handshake and CSI
	// mounts). Unconditionally overwritten by the Infrastructure implementation
	// like CreateLimiter, so a value set by an API caller is discarded; nil
	// means this process is not configured for runtime TLS.
	RuntimeTLSBundle *runtime.TLSBundle `json:"-"`
	// TrafficAccessTokenValidity is Manager-owned issuance policy. API callers
	// cannot override it because SandboxManager replaces it before delegation.
	TrafficAccessTokenValidity time.Duration `json:"-"`
	// ControlPlaneSource is the control plane that drives this clone. See the
	// field of the same name on ClaimSandboxOptions.
	ControlPlaneSource string `json:"controlPlaneSource,omitempty"`
	// TemplateBuild restores a captured template Build whose Version is the restore definition.
	TemplateBuild *TemplateBuild `json:"-"`
	// InitRuntime replaces the runtime initialization recorded by the checkpoint.
	InitRuntime *config.InitRuntimeOptions `json:"-"`
}

// TemplateBuild identifies a resolved build without backend clients or callbacks.
type TemplateBuild struct {
	Namespace string
	// Name is the logical template name shared by independent Builds.
	Name    string
	BuildID string
	// UID distinguishes a Build from a later Build that reuses its ID.
	UID string
	// Submitted reports that the build definition has been accepted.
	Submitted bool
	// Deliverable reflects the backend's published-build eligibility check.
	Deliverable bool
	Phase       string
	Message     string
	// CheckpointID restores a captured Build and is empty for a static definition.
	CheckpointID string
	// Deleting reports that Kubernetes deletion has been requested.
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

// TemplateEntry projects one template name in the catalog. Build is the
// default Ready Build (or the latest Build when none is Ready). LatestBuild
// independently tracks the newest Build, and CreatedAt is the oldest visible Build time.
type TemplateEntry struct {
	Build       TemplateBuild
	LatestBuild TemplateBuild
	CreatedAt   time.Time
	BuildCount  int
}

type CreateTemplateBuildOptions struct {
	Namespace string
	Name      string
	BuildID   string
	CPUCount  int64
	MemoryMB  int64
	Runtimes  []string
}

// SupersedeTemplateBuildsOptions identifies the template name's older unsubmitted Builds to delete.
type SupersedeTemplateBuildsOptions struct {
	Namespace string
	Name      string
	// KeepBuildID identifies the reservation; only Drafts strictly older than it are superseded.
	KeepBuildID string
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
	Steps               []sandboxtemplate.BuildStep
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
