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

// Package models provides data models for the E2B sandbox API.
package models

import (
	"encoding/json"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/openkruise/agents/api/v1alpha1"
)

// The SandboxState constants mirror the upstream E2B API state schema, which
// enumerates only running and paused. Do not add or change values here unless
// the E2B schema itself changes; internal lifecycle states must be mapped onto
// these values (see e2bSandboxState) or kept out of responses entirely.
const (
	SandboxStateRunning = "running"
	SandboxStatePaused  = "paused"
)

// Sandbox represents an E2B sandbox running as a Kubernetes Pod
type Sandbox struct {
	TemplateID                   string                `json:"templateID"`
	SandboxID                    string                `json:"sandboxID"`
	ClientID                     string                `json:"clientID"`
	StartedAt                    string                `json:"startedAt"`
	EndAt                        string                `json:"endAt"`
	EnvdVersion                  string                `json:"envdVersion"`
	EnvdAccessToken              string                `json:"envdAccessToken,omitempty"`
	TrafficAccessToken           string                `json:"trafficAccessToken,omitempty"`
	TrafficAccessTokenExpiration string                `json:"trafficAccessTokenExpiration,omitempty"`
	Domain                       string                `json:"domain"`
	CPUCount                     int64                 `json:"cpuCount"`
	MemoryMB                     int64                 `json:"memoryMB"`
	DiskSizeMB                   int64                 `json:"diskSizeMB"`
	Alias                        string                `json:"alias"`
	Metadata                     map[string]string     `json:"metadata"`
	State                        string                `json:"state"`
	Network                      *SandboxNetworkConfig `json:"network,omitempty"`
	// E2B SDKs require both keys even when retention is not reported yet.
	PausedRetentionSeconds *int64     `json:"pausedRetentionSeconds"`
	ExpiresAt              *time.Time `json:"expiresAt"`
}

// TrafficAccessToken is returned by the Kruise traffic-token refresh endpoint.
type TrafficAccessToken struct {
	TrafficAccessToken           string `json:"trafficAccessToken"`
	TrafficAccessTokenExpiration string `json:"trafficAccessTokenExpiration"`
}

// SandboxAutoResumeConfig mirrors the E2B API's autoResume field.
// When Enabled is true, the sandbox declares
// spec.autoPausePolicy.resume.onIngressTraffic so the sandbox-gateway
// will auto-resume it on incoming traffic after it is paused.
type SandboxAutoResumeConfig struct {
	Enabled bool `json:"enabled"`
}

// NewSandboxRequest represents a request to create a new sandbox
type NewSandboxRequest struct {
	TemplateID string `json:"templateID"`
	Timeout    int    `json:"timeout,omitempty"`
	AutoPause  bool   `json:"autoPause,omitempty"`
	// AutoPauseMemory is the wire field for lifecycle.onTimeout.keepMemory.
	// An omitted value inherits the template's memory persistence policy.
	// known-limit: the Sandbox-wide setting also affects manual pauses;
	// timeout-only persistence would require a separate pause policy.
	AutoPauseMemory     *bool                   `json:"autoPauseMemory,omitempty"`
	AutoResume          SandboxAutoResumeConfig `json:"autoResume,omitempty"`
	AllowInternetAccess *bool                   `json:"allow_internet_access,omitempty"`
	Metadata            map[string]string       `json:"metadata,omitempty"`
	EnvVars             EnvVars                 `json:"envVars,omitempty"`
	VolumeMounts        []VolumeMount           `json:"volumeMounts,omitempty"`
	Network             *SandboxNetworkConfig   `json:"network,omitempty"`

	Extensions NewSandboxRequestExtension `json:"-"`

	// SecurityRulesJSON is the normalized agents.kruise.io/security-rules
	// annotation value produced by the server from either input entry. It is
	// never decoded from the request body.
	SecurityRulesJSON string `json:"-"`
}

type SandboxNetworkConfig struct {
	AllowOut []string `json:"allowOut,omitempty"`
	DenyOut  []string `json:"denyOut,omitempty"`
	// EgressProxy mirrors the upstream E2B top-level field. It is not
	// supported by the L7 egress policy engine and must be absent. It is
	// modeled as an opaque value so any shape is rejected explicitly instead
	// of being silently dropped by the decoder.
	EgressProxy json.RawMessage `json:"egressProxy,omitempty"`
	// MaskRequestHost mirrors the upstream E2B top-level field. It is not
	// supported and must be absent.
	MaskRequestHost *string `json:"maskRequestHost,omitempty"`
	// Rules maps a target domain to its egress rules. It is the native E2B
	// network.rules field; header transforms are normalized into the
	// agents.kruise.io/security-rules annotation. L4 allowOut/denyOut keep
	// their existing TrafficPolicy behavior.
	Rules map[string][]SandboxNetworkRule `json:"rules,omitempty"`
}

// SandboxNetworkRule is one per-domain entry of the E2B network.rules field.
// Per the upstream spec its only property is transform.
type SandboxNetworkRule struct {
	// Transform describes request transformations applied on egress.
	// +optional
	Transform *SandboxNetworkTransform `json:"transform,omitempty"`
}

// SandboxNetworkTransform is the E2B transform block. Headers are injected
// or overridden; an existing header with the same name is replaced.
type SandboxNetworkTransform struct {
	// Headers maps header names to plaintext values.
	// +optional
	Headers map[string]string `json:"headers,omitempty"`
}

type SandboxNetworkUpdateConfig struct {
	AllowInternetAccess *bool    `json:"allow_internet_access,omitempty"`
	AllowOut            []string `json:"allowOut,omitempty"`
	DenyOut             []string `json:"denyOut,omitempty"`
	// EgressProxy / MaskRequestHost mirror the upstream E2B top-level
	// fields; both are unsupported and must be absent (see
	// SandboxNetworkConfig).
	EgressProxy     json.RawMessage `json:"egressProxy,omitempty"`
	MaskRequestHost *string         `json:"maskRequestHost,omitempty"`
	// Rules carries full-replacement L7 security rules: a nil map (field
	// absent) keeps the existing rule chain, an explicit empty object clears
	// it, and a non-empty map replaces it after the same validation as
	// creation.
	Rules map[string][]SandboxNetworkRule `json:"rules,omitempty"`
}

// VolumeMount represents a volume mount configuration for the sandbox
type VolumeMount struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type NewSandboxRequestExtension struct {
	InplaceUpdate                InplaceUpdateExtension
	CSIMount                     CSIMountExtension
	SkipInitRuntime              bool
	ReserveFailedSandboxFor      *time.Duration
	ReservePausedSandboxDuration string
	CreateOnNoStock              bool
	WaitReadySeconds             int
	TimeoutSeconds               int
	NeverTimeout                 bool
	ReturnPodIP                  bool
	Labels                       map[string]string
	Name                         string
	GenerateName                 string
	// SecurityRules holds the parsed value of the reserved
	// e2b.agents.kruise.io/security-rules metadata key. Parsing happens at
	// extension-parse time; validation and normalization happen in the e2b
	// server layer before the sandbox is created. A successful parse yields
	// at least one rule, so a non-empty slice means the key was sent.
	SecurityRules []v1alpha1.SecurityRule
}

type InplaceUpdateExtension struct {
	Image     string
	Resources *InplaceUpdateResourcesExtension
}

type InplaceUpdateResourcesExtension struct {
	Requests corev1.ResourceList
	Limits   corev1.ResourceList
}

type CSIMountExtension struct {
	MountConfigs []v1alpha1.CSIMountConfig `json:"mountConfigs"` // list of CSI mount configurations
}

// SandboxMetadata represents metadata for a sandbox
type SandboxMetadata map[string]string

// EnvVars represents environment variables for a sandbox
type EnvVars map[string]string

type SetTimeoutRequest struct {
	TimeoutSeconds int `json:"timeout"`
}

// PauseSandboxRequest is the optional body of POST /sandboxes/{sandboxID}/pause.
// memory defaults to true, meaning the sandbox pauses with its persisted pause
// policy. known-limit: memory=false asks for a filesystem-only pause, which is
// not supported yet, so the API layer rejects it instead of silently pausing
// with memory.
type PauseSandboxRequest struct {
	Memory *bool `json:"memory,omitempty"`
}

// NewSnapshotRequest is the body of POST /sandboxes/{sandboxID}/snapshots.
type NewSnapshotRequest struct {
	// Name is the optional E2B-compatible snapshot alias: scoped to the owner,
	// and a new snapshot with the same name supersedes the existing Succeeded one.
	// nil and "" behave as an unnamed snapshot. The accepted name format is a
	// sandbox-backend storage constraint (label-value rules) enforced by the
	// backend, not at the API layer.
	Name *string `json:"name,omitempty"`
	// Memory selects the snapshot contents when no persistent-contents header
	// is present: true maps to memory and filesystem, false maps to filesystem,
	// and nil keeps the sandbox default.
	Memory     *bool                       `json:"memory,omitempty"`
	Extensions NewSnapshotRequestExtension `json:"-"`
}

type NewSnapshotRequestExtension struct {
	KeepRunning        *bool
	TTL                *string
	PersistentContents []string
	WaitSuccessSeconds int
}

const (
	// CDPPort is the port used for CDP (Chrome DevTools Port) communication
	CDPPort = 9222
)
