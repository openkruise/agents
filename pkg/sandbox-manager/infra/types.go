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

// ClaimSandboxOptions adds network policy to the shared claim options.
// Its Modifier takes a claim.Handle for mutations in the shared claim flow.
type ClaimSandboxOptions struct {
	claim.Options
	Network *SandboxNetworkOptions `json:"-"`
}

type CloneSandboxOptions struct {
	Namespace          string                       `json:"namespace,omitempty"`
	User               string                       `json:"user"`
	CheckPointID       string                       `json:"checkPointID"`
	LockString         string                       `json:"lockString"`
	Admission          *SandboxAdmission            `json:"-"`
	WaitReadyTimeout   time.Duration                `json:"waitReadyTimeout"`
	CloneTimeout       time.Duration                `json:"cloneTimeout"`
	CSIMount           *config.CSIMountOptions      `json:"CSIMount"`
	Modifier           func(sbx claim.Handle) error `json:"-"`
	Network            *SandboxNetworkOptions       `json:"-"`
	CreateLimiter      *rate.Limiter                `json:"-"`
	SkipWaitCheckpoint bool                         `json:"skipWaitCheckpoint"`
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
}

type CreateCheckpointOptions struct {
	// Alias is the optional checkpoint alias; empty means the checkpoint has
	// none. Implementations that persist the alias in a Kubernetes label must
	// reject values that are not valid label values.
	Alias              string        `json:"alias,omitempty"`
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
