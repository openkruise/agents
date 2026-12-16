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
	"context"
	"errors"
	"time"

	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openkruise/agents/pkg/cache"
	claim "github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/utils/timeout"
)

// ResourceList and SandboxResource are neutral, backend-independent resource
// summaries defined once in pkg/lifecycle/claim so the claim engine and the
// independent Sandbox controller can share them. The infra aliases keep the
// established infra.* names for sandbox-manager callers.
type (
	ResourceList    = claim.ResourceList
	SandboxResource = claim.SandboxResource
)

type QuotaSandboxSourceProvider interface {
	GetQuotaSandboxSource() QuotaSandboxSource
}

// SandboxRouteEvent carries one Sandbox observation or deletion. Normal
// deletions include their Kubernetes resource version; an empty deletion
// resource version is reserved for DeletedFinalStateUnknown.
type SandboxRouteEvent struct {
	Sandbox Sandbox
	Delete  *sandboxroute.Route
}

// SandboxRouteEventHandler consumes one neutral Sandbox informer event.
type SandboxRouteEventHandler func(context.Context, SandboxRouteEvent)

// SandboxRouteSource hides backend-specific informer registration. Sources
// emit only Sandboxes within their configured observation scope, leaving
// projection and route mutation in Manager. A subscription lives for the
// process lifetime.
type SandboxRouteSource interface {
	Subscribe(context.Context, SandboxRouteEventHandler) error
}

type QuotaSandboxSource interface {
	ListLiveQuotaSandboxesByOwner(context.Context, string) ([]QuotaSandboxSnapshot, error)
	Subscribe(context.Context, func(QuotaSandboxEvent)) (QuotaSandboxSubscription, error)
	Healthy() bool
}

type QuotaSandboxSnapshot struct {
	Owner      string
	LockString string
	Resource   SandboxResource
	Live       bool
	Running    bool
}

type QuotaSandboxEvent struct {
	Snapshot QuotaSandboxSnapshot
	Deleted  bool
}

type QuotaSandboxSubscription interface {
	Remove() error
}

type TimeoutUpdateResult struct {
	Updated bool
}

type PauseOptions struct {
	Timeout          *timeout.Options
	ExtraAnnotations map[string]string
}

// ResumeOptions configures a Resume operation.
//
// Timeout, when non-nil, is written atomically with Spec.Paused=false so
// the controller's auto-pause action cannot fire on the stale PauseTime
// between Resume returning and the caller writing the real business
// timeout. Pass nil to skip the atomic write (the caller accepts that
// PauseTime may remain stale until the next write).
type ResumeOptions struct {
	Timeout *timeout.Options
}

type HasTemplateOptions struct {
	Namespace string
	Name      string
	NoWait    bool
}

type HasCheckpointOptions struct {
	Namespace    string
	CheckpointID string
	NoWait       bool
}

type GetSandboxOptions struct {
	Namespace string
	SandboxID string
}

// IssueTrafficAccessTokenOptions binds issuance to the Sandbox returned by
// the original authorized lookup. Within that lookup's namespace scope, Infra
// verifies the same instance before and after issuance and passes each
// observation to Validate for the Manager's policy checks.
type IssueTrafficAccessTokenOptions struct {
	Sandbox           Sandbox
	Namespace         string
	RequestedValidity time.Duration
	Validate          func(Sandbox) error
}

// TrafficAccessToken is a transient token returned by an issuance operation.
// It must never be persisted by an Infrastructure implementation.
type TrafficAccessToken struct {
	Token      string
	Expiration time.Time
}

type SelectSandboxesOptions struct {
	Namespace string
	User      string
}

type SelectSucceededCheckpointsOptions struct {
	Namespace string
	User      string
}

type DeleteCheckpointOptions struct {
	Namespace    string
	CheckpointID string
	// User requesting deletion. If non-empty, infra will verify
	// the checkpoint's AnnotationOwner matches before proceeding with deletion.
	User string
}

type CreateVolumeOptions struct {
	Namespace        string
	Name             string
	UserID           string
	StorageSize      resource.Quantity
	StorageClass     string
	AccessMode       string
	WaitBoundTimeout time.Duration
}

type ListVolumesOptions struct {
	Namespace string
	UserID    string
}

type GetVolumeOptions struct {
	Namespace string
	VolumeID  string
	UserID    string
}

type DeleteVolumeOptions struct {
	Namespace string
	VolumeID  string
	UserID    string
}

type VolumeInfo struct {
	Name     string `json:"name,omitempty"`
	VolumeID string `json:"volumeID,omitempty"`
}

// SandboxNetworkConfig describes outbound access and request header assignments by domain.
type SandboxNetworkConfig struct {
	AllowOut            []string
	DenyOut             []string
	AllowInternetAccess *bool
	// On creation, a non-nil map records supplied rules even when no assignments remain.
	// On update, nil preserves assignments and an empty map clears them.
	HeaderRules map[string]map[string]string
}

// SecurityProfileOptions contains mutually exclusive OpenKruise security inputs.
type SecurityProfileOptions struct {
	Profile *string
	// Rules is the legacy inline security-rules JSON array.
	Rules *string
}

// SandboxNetworkOptions contains the network configuration and optional native
// security inputs for claiming or cloning a sandbox.
type SandboxNetworkOptions struct {
	NetworkConfig   SandboxNetworkConfig
	SecurityProfile *SecurityProfileOptions
}

var (
	ErrNetworkHeadersWithInlineRules   = errors.New("network header rules conflict with inline security rules")
	ErrNetworkHeadersWithInlineProfile = errors.New("network header rules conflict with an inline security profile")
	ErrInlineSecurityRulesWithProfile  = errors.New("inline security rules conflict with an inline security profile")
	ErrEmptyInlineSecurityRules        = errors.New("inline security rules must not be empty")
	ErrInvalidInlineSecurityRules      = errors.New("invalid inline security rules")
	ErrInvalidInlineSecurityProfile    = errors.New("invalid inline security profile")
	ErrInvalidNetworkAllowOut          = errors.New("invalid allowed destinations")
	ErrInvalidNetworkDenyOut           = errors.New("invalid denied destinations")
	ErrInvalidNetworkHeaderRules       = errors.New("invalid network header rules")
)

type Builder interface {
	Build() Infrastructure
}

// RouteReader exposes local route state needed to detect an informer
// cache hit that lags a previously observed routing event.
type RouteReader interface {
	LoadRoute(sandboxID string) (sandboxroute.Route, bool)
}

// ErrSandboxNotFound reports that a claimed sandbox definitively does not
// exist. It is the boundary contract of Infrastructure.GetSandbox: callers
// classify a lookup failure with errors.Is against this sentinel, so an
// implementation must wrap its own not-found error with it and must not report
// an inconclusive failure (transport error, cache outage, expired context) as
// a not-found.
var ErrSandboxNotFound = errors.New("sandbox not found")

// ErrSandboxIDAmbiguous reports that more than one claimed sandbox matches an
// ID. This is a backend identity fault: callers must reject the conflicting
// candidates rather than treating them as absent or choosing one. Implementations
// preserve their underlying cause when wrapping this sentinel.
var ErrSandboxIDAmbiguous = errors.New("sandbox ID is ambiguous")

type Infrastructure interface {
	Run(ctx context.Context) error // Starts the infrastructure
	Stop(ctx context.Context)      // Stops the infrastructure
	// HasTemplate may wait for backend visibility unless NoWait is set and must honor ctx cancellation.
	HasTemplate(ctx context.Context, opts HasTemplateOptions) (bool, error)
	// HasCheckpoint may wait for backend visibility unless NoWait is set and must honor ctx cancellation.
	HasCheckpoint(ctx context.Context, opts HasCheckpointOptions) (bool, error)
	GetCache() cache.Provider // Get the CacheProvider for the infra
	GetSandboxRouteSource() SandboxRouteSource
	SelectSandboxes(ctx context.Context, opts SelectSandboxesOptions) ([]Sandbox, error)
	// GetSandbox looks up a claimed sandbox. Implementations may poll or fall
	// back while ctx is live; callers must pass a context with a deadline.
	// A definitive miss must be reported as ErrSandboxNotFound; any other
	// failure keeps its own error so callers can tell "absent" from "unknown".
	GetSandbox(ctx context.Context, opts GetSandboxOptions) (Sandbox, error)
	IssueTrafficAccessToken(ctx context.Context, opts IssueTrafficAccessTokenOptions) (TrafficAccessToken, error)
	ListTemplates(ctx context.Context, namespace string) ([]TemplateInfo, error)
	// GetTemplate reports ErrorNotFound only when the backend determines the template is absent.
	GetTemplate(ctx context.Context, namespace, name string) (TemplateInfo, error)
	SelectSucceededCheckpoints(ctx context.Context, opts SelectSucceededCheckpointsOptions) ([]CheckpointInfo, error)
	ClaimSandbox(ctx context.Context, opts ClaimSandboxOptions) (Sandbox, ClaimMetrics, error)
	CloneSandbox(ctx context.Context, opts CloneSandboxOptions) (Sandbox, CloneMetrics, error)
	CreateTemplateBuild(ctx context.Context, opts CreateTemplateBuildOptions) error
	// SupersedeTemplateBuilds requests the deletion of active Drafts created
	// strictly before KeepBuildID under the same template name; the
	// ownerReference garbage collection releases their build sandboxes.
	SupersedeTemplateBuilds(ctx context.Context, opts SupersedeTemplateBuildsOptions) error
	GetTemplateBuild(ctx context.Context, opts GetTemplateBuildOptions) (TemplateBuild, error)
	SubmitTemplateBuild(ctx context.Context, opts SubmitTemplateBuildOptions) error
	// FindReadyTemplateBuild looks up one Build by ID. It returns nil for an
	// absent Build and a not-found error for an existing, undeliverable Build.
	FindReadyTemplateBuild(ctx context.Context, namespace, buildID string) (*TemplateBuild, error)
	// ListTemplateBuildCandidates returns lightweight observations for all Builds
	// of the named template, including Builds that cannot be delivered.
	ListTemplateBuildCandidates(ctx context.Context, namespace, name string) ([]TemplateBuildCandidate, error)
	// PrepareBuildSandboxForUpload selects the template name's active Draft, waits for
	// its placeholder sandbox, binds its execution identity, and prepares its runtime token.
	PrepareBuildSandboxForUpload(ctx context.Context, namespace, name, token string) (Sandbox, error)
	// ListTemplateBuilds enumerates Build Versions, optionally restricted to a logical template name.
	ListTemplateBuilds(ctx context.Context, namespace, name string) ([]TemplateBuild, error)
	// DeleteTemplateBuild requests deletion of the selected Build UID.
	DeleteTemplateBuild(ctx context.Context, build TemplateBuild) error
	DeleteCheckpoint(ctx context.Context, opts DeleteCheckpointOptions) error
	CreateVolume(ctx context.Context, opts CreateVolumeOptions) (*VolumeInfo, error)
	ListVolumes(ctx context.Context, opts ListVolumesOptions) ([]*VolumeInfo, error)
	// GetVolume resolves a volume by its ID in the given namespace. UserID is
	// the caller: a volume owned by someone else yields a nil result with no
	// error and the denial is logged; an unowned volume is accessible to any
	// caller. A missing volume (including a PV without a bound PVC in the
	// namespace) is reported as an ErrorNotFound domain error.
	GetVolume(ctx context.Context, opts GetVolumeOptions) (*VolumeInfo, error)
	DeleteVolume(ctx context.Context, opts DeleteVolumeOptions) error
	// GetStorageClass reads a cluster StorageClass by name through the cache.
	GetStorageClass(ctx context.Context, name string) (*storagev1.StorageClass, error)
	// ListStorageClasses lists cluster StorageClasses through the cache.
	ListStorageClasses(ctx context.Context) (*storagev1.StorageClassList, error)
}

type Sandbox interface {
	metav1.Object                                         // For K8s object metadata access
	Pause(ctx context.Context, opts PauseOptions) error   // Pause a Sandbox
	Resume(ctx context.Context, opts ResumeOptions) error // Resume a paused Sandbox
	GetIP() string
	// GetState returns a pkg/sandboxstate value and a backend diagnostic reason.
	GetState() (string, string)
	// GetSandboxID returns the label-aware public Sandbox ID: the short ID from
	// the sandbox-id label when assigned, otherwise the legacy namespace--name form.
	GetSandboxID() string
	GetOwner() string
	// GetQuotaAllocationID returns the bound instance's persisted quota ID, or an empty string if absent.
	GetQuotaAllocationID() string
	// GetRoute returns a route observation for the bound instance.
	GetRoute(ctx context.Context) (sandboxroute.Route, error)
	GetTemplate() string          // Get the template name of the Sandbox
	GetResource() SandboxResource // Get the CPU / Memory requirements of the Sandbox
	// GetTrafficAccessToken returns the access token minted for accessing this
	// sandbox through the sandbox gateway. It is a transient, per-operation value
	// carried in memory (never persisted to the CR); it is empty unless the
	// sandbox opted into access-token issuance during claim or clone.
	GetTrafficAccessToken() string
	// GetTrafficAccessTokenExpiration returns the expiration time (RFC3339) of
	// the traffic access token minted during claim or clone. Like
	// GetTrafficAccessToken, it is a transient, per-operation value carried in
	// memory; it is empty unless the sandbox opted into access-token issuance.
	GetTrafficAccessTokenExpiration() string
	SetImage(image string)
	GetImage() string
	SetPodLabels(labels map[string]string)
	GetPodLabels() map[string]string
	SetPodAnnotations(annotations map[string]string)
	GetPodAnnotations() map[string]string
	SetTimeout(opts timeout.Options)
	// EnableWakeOnIngressTraffic arms the wake-on-ingress-traffic resume rule
	// on the sandbox spec. A positive pauseTimeout becomes the rule's
	// PauseTimeout so a traffic wake re-arms auto-pause with it; a
	// non-positive pauseTimeout leaves PauseTimeout unset and the wake does
	// not re-arm auto-pause.
	EnableWakeOnIngressTraffic(pauseTimeout time.Duration)
	// ClearWakeOnIngressTraffic removes the wake-on-ingress-traffic resume
	// rule and prunes now-empty parent policy nodes so a pooled spec stays
	// byte-identical to a fresh one.
	ClearWakeOnIngressTraffic()
	SaveTimeoutWithPolicy(ctx context.Context, opts SaveTimeoutOptions, policy timeout.UpdatePolicy) (TimeoutUpdateResult, error)
	GetTimeout() timeout.Options
	GetClaimTime() (time.Time, error)
	Kill(ctx context.Context) error                                    // Delete the Sandbox resource
	CSIMount(ctx context.Context, driver string, request string) error // request is string config for csi.NodePublishVolumeRequest
	CreateCheckpoint(ctx context.Context, opts CreateCheckpointOptions) (string, error)
	// CreateNetworkPolicy completes network policy installation for a new sandbox.
	CreateNetworkPolicy(ctx context.Context, network SandboxNetworkConfig) error
	// UpdateNetworkPolicy replaces destination lists and updates header rules when supplied.
	UpdateNetworkPolicy(ctx context.Context, network SandboxNetworkConfig) error
	// SelectNetworkPolicy returns the sandbox's current outbound destinations.
	SelectNetworkPolicy(ctx context.Context) (*SandboxNetworkConfig, error)
}

type CheckpointInfo struct {
	Name              string
	Namespace         string
	Phase             string
	SandboxID         string
	CheckpointID      string
	CreationTimestamp string
}
