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
	"strings"
	"time"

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
	Timeout         *timeout.Options
	PausedRetention *string
}

// ResumeOptions configures a Resume operation.
//
// Timeout, when non-nil, is written atomically with Spec.Paused=false so
// the controller's auto-pause action cannot fire on the stale PauseTime
// between Resume returning and the caller writing the real business
// timeout. Pass nil to skip the atomic write (the caller accepts that
// PauseTime may remain stale until the next write).
type ResumeOptions struct {
	Timeout    *timeout.Options
	OpenKruise OpenKruiseResumeOptions
}

type OpenKruiseResumeOptions struct {
	// RequireObservedVersion binds the write to the Sandbox observation used
	// to compute the options. The caller must re-evaluate them on conflict.
	RequireObservedVersion bool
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
	User      string // Restrict the final observation to this owner when set.
}

// IssueTrafficAccessTokenOptions provides the original lookup scope and the
// Manager's read-only policy check. The backend verifies the bound instance
// and calls Validate before and after issuance.
type IssueTrafficAccessTokenOptions struct {
	// Namespace is the tenant scope used for the original instance lookup.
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
	Namespace  string
	Name       string
	UserID     string
	ByteSize   int64 // Zero requests the backend default.
	OpenKruise OpenKruiseCreateVolumeOptions
}

// OpenKruiseCreateVolumeOptions carries the storage settings read by sandboxcr.
type OpenKruiseCreateVolumeOptions struct {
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

type CreateSecretOptions struct {
	Namespace             string
	Team                  string
	Name                  string
	Value                 string
	Metadata              map[string]string
	RandomizedPlaceholder string
	MaxSecrets            int
}

type SecretInfo struct {
	ID                    string
	Team                  string
	Name                  string
	CurrentVersion        int64
	Metadata              map[string]string
	CreatedAt             time.Time
	UpdatedAt             time.Time
	RandomizedPlaceholder string
}

type ListSecretsOptions struct {
	Namespace string
	Team      string
}

type GetSecretOptions struct {
	Namespace string
	Team      string
	SecretID  string
}

type UpdateSecretOptions struct {
	Namespace string
	Team      string
	SecretID  string
	// Value is the new value; nil keeps the current one.
	Value *string
	// Metadata replaces the current metadata; nil keeps it and an empty map clears it.
	Metadata map[string]string
}

type DeleteSecretOptions struct {
	Namespace string
	Team      string
	SecretID  string
}

// SandboxNetworkConfig describes outbound access and request header assignments by domain.
type SandboxNetworkConfig struct {
	AllowOut            []string
	DenyOut             []string
	AllowInternetAccess *bool
	// On creation, a non-nil map records supplied rules even when no assignments remain.
	// On update, nil preserves assignments and an empty map clears them.
	HeaderRules map[string]map[string]string
	// RulesReferenceSecrets reports that the submitted rules referenced a
	// secret even though a later transform replaced every such header value.
	// Nothing in HeaderRules would resolve it, yet the request is rejected
	// wherever a kept reference would be.
	RulesReferenceSecrets bool
	// Team is the team that owns the sandbox's secret references. Annotation-backed
	// policies record it at delivery; updates keep the recorded value.
	Team string
}

const SecretPlaceholderPrefix = "${e2b.secrets." // #nosec G101 -- placeholder prefix, not a credential

func HasSecretPlaceholders(rules map[string]map[string]string) bool {
	for _, headers := range rules {
		for _, value := range headers {
			if strings.Contains(value, SecretPlaceholderPrefix) {
				return true
			}
		}
	}
	return false
}

// ReferencesSecrets reports whether the request behind the rules relied on a
// secret: a reference that the merged rules keep, or one that they dropped.
func (c SandboxNetworkConfig) ReferencesSecrets() bool {
	return c.RulesReferenceSecrets || HasSecretPlaceholders(c.HeaderRules)
}

// SecurityProfileOptions contains mutually exclusive OpenKruise security inputs.
type SecurityProfileOptions struct {
	Profile *string
	// Rules is the legacy inline security-rules JSON array.
	Rules *string
}

var (
	ErrNetworkHeadersWithInlineRules       = errors.New("network header rules conflict with inline security rules")
	ErrNetworkHeadersWithInlineProfile     = errors.New("network header rules conflict with an inline security profile")
	ErrInlineSecurityRulesWithProfile      = errors.New("inline security rules conflict with an inline security profile")
	ErrEmptyInlineSecurityRules            = errors.New("inline security rules must not be empty")
	ErrInvalidInlineSecurityRules          = errors.New("invalid inline security rules")
	ErrInvalidInlineSecurityProfile        = errors.New("invalid inline security profile")
	ErrInvalidNetworkAllowOut              = errors.New("invalid allowed destinations")
	ErrInvalidNetworkDenyOut               = errors.New("invalid denied destinations")
	ErrInvalidNetworkHeaderRules           = errors.New("invalid network header rules")
	ErrSecretPlaceholderRequiresAnnotation = errors.New("secret placeholders require --e2b-network-annotation")
	ErrSecretPlaceholderRequiresRecreation = errors.New("secret placeholders require a sandbox delivered with a team-bound e2b-network annotation")
)

type Builder interface {
	Build() Infrastructure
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

// TemplateBuildProvider is an optional capability of the selected Infrastructure.
// Backends without it still support ordinary templates and checkpoints. Once
// advertised, lookup failures are errors and must not trigger legacy fallback.
type TemplateBuildProvider interface {
	CreateTemplateBuild(ctx context.Context, opts CreateTemplateBuildOptions) error
	GetTemplateBuild(ctx context.Context, opts GetTemplateBuildOptions) (TemplateBuild, error)
	SubmitTemplateBuild(ctx context.Context, opts SubmitTemplateBuildOptions) error
	// ResolveTemplateBuild selects by exact ID first, then by logical name.
	// A missing ID and name return nil. An existing but unavailable selection returns an error.
	ResolveTemplateBuild(ctx context.Context, namespace, source string) (*TemplateBuild, error)
	// ListTemplateCatalog summarizes visible groups, optionally restricted to a logical name.
	ListTemplateCatalog(ctx context.Context, namespace, name string) ([]TemplateEntry, error)
	// PrepareBuildSandboxForUpload returns the active Draft's verified route,
	// including the runtime token that authorizes uploads.
	PrepareBuildSandboxForUpload(ctx context.Context, namespace, name string) (*sandboxroute.Route, error)
	// ListTemplateBuilds enumerates Build Versions, optionally restricted to a logical template name.
	ListTemplateBuilds(ctx context.Context, namespace, name string) ([]TemplateBuild, error)
	// DeleteTemplateBuild requests deletion of the selected Build revision.
	DeleteTemplateBuild(ctx context.Context, build TemplateBuild) error
}

type Infrastructure interface {
	Run(ctx context.Context) error // Starts the infrastructure
	Stop(ctx context.Context)      // Stops the infrastructure
	// NamespaceExists returns (false, nil) only for a definitive miss.
	NamespaceExists(ctx context.Context, namespace string) (bool, error)
	// HasTemplate may wait for backend visibility unless NoWait is set and must honor ctx cancellation.
	HasTemplate(ctx context.Context, opts HasTemplateOptions) (bool, error)
	// HasCheckpoint may wait for backend visibility unless NoWait is set and must honor ctx cancellation.
	HasCheckpoint(ctx context.Context, opts HasCheckpointOptions) (bool, error)
	GetCache() cache.Provider // Get the CacheProvider for the infra
	GetSandboxRouteSource() sandboxroute.Source
	// SelectSandboxes returns sandboxes in the requested scope. If distinct
	// instances in that scope share a public ID, return ErrSandboxIDAmbiguous
	// instead of returning either instance. Check before Manager filters or
	// paginates the results.
	SelectSandboxes(ctx context.Context, opts SelectSandboxesOptions) ([]Sandbox, error)
	// GetSandbox looks up a claimed sandbox. Implementations may poll or fall
	// back while ctx is live; callers must pass a context with a deadline.
	// A missing sandbox or one outside the requested scope returns
	// ErrSandboxNotFound. Preserve other failures, including ID conflicts.
	GetSandbox(ctx context.Context, opts GetSandboxOptions) (Sandbox, error)
	ListTemplates(ctx context.Context, namespace string) ([]TemplateInfo, error)
	// GetTemplate reports ErrorNotFound only when the backend determines the template is absent.
	GetTemplate(ctx context.Context, namespace, name string) (TemplateInfo, error)
	SelectSucceededCheckpoints(ctx context.Context, opts SelectSucceededCheckpointsOptions) ([]CheckpointInfo, error)
	// CreateSandbox installs the requested network policy before returning a
	// sandbox. The backend handles failed attempts and returns nil on error.
	CreateSandbox(ctx context.Context, opts CreateSandboxOptions) (Sandbox, error)
	DeleteCheckpoint(ctx context.Context, opts DeleteCheckpointOptions) error
	CreateVolume(ctx context.Context, opts CreateVolumeOptions) (*VolumeInfo, error)
	ListVolumes(ctx context.Context, opts ListVolumesOptions) ([]VolumeInfo, error)
	// GetVolume resolves a volume by its ID in the given namespace. UserID is
	// the caller: a volume owned by someone else yields a nil result with no
	// error and the denial is logged; an unowned volume is accessible to any
	// caller. A missing volume (including a PV without a bound PVC in the
	// namespace) is reported as an ErrorNotFound domain error.
	GetVolume(ctx context.Context, opts GetVolumeOptions) (*VolumeInfo, error)
	DeleteVolume(ctx context.Context, opts DeleteVolumeOptions) error
	// CreateSecret stores one secret and returns the written state. A name conflict
	// within the team is ErrorConflict and a reached MaxSecrets is ErrorQuotaExceeded.
	CreateSecret(ctx context.Context, opts CreateSecretOptions) (*SecretInfo, error)
	// ListSecrets returns the team's secrets from the cache.
	ListSecrets(ctx context.Context, opts ListSecretsOptions) ([]*SecretInfo, error)
	// GetSecret resolves a secret by ID or canonical name through the cache. A
	// secret of another team is reported as ErrorNotFound, the same as a missing
	// one.
	GetSecret(ctx context.Context, opts GetSecretOptions) (*SecretInfo, error)
	// UpdateSecret changes the value and/or metadata of the team's secret and
	// returns the written state. A value change increments CurrentVersion.
	UpdateSecret(ctx context.Context, opts UpdateSecretOptions) (*SecretInfo, error)
	DeleteSecret(ctx context.Context, opts DeleteSecretOptions) error
}

// Sandbox exposes reads and operations of a bound instance to Manager.
type Sandbox interface {
	// Describe returns a detached observation. Filtering and sorting only need
	// individual fields, so they can run before building the page's results.
	Describe() SandboxInfo
	// Credentials reads the same observation without issuing or refreshing tokens.
	Credentials() SandboxCredentials
	// ClaimTimeKey returns the raw persisted claim-time string used as a
	// pagination sort key; unlike SandboxInfo.ClaimTime, it is not parsed.
	ClaimTimeKey() string
	// MatchesMetadata reports whether the instance matches a metadata filter.
	// Each backend defines matching against its persisted metadata; the
	// OpenKruise compatibility behavior is annotation-only and treats a
	// missing key as an empty value. This is not the same projection as
	// SandboxInfo.Metadata.
	MatchesMetadata(map[string]string) bool
	// GetOwner returns the owning user ID.
	GetOwner() string
	// GetNamespace returns the backend's tenant scope, such as the OpenKruise namespace.
	GetNamespace() string
	// GetName returns the backend instance name within the namespace.
	GetName() string
	// GetSandboxID returns the public ID of the bound instance.
	GetSandboxID() string
	// GetQuotaAllocationID returns the persisted quota ID, or an empty string if absent.
	GetQuotaAllocationID() string
	// GetRoute returns a route observation for the bound instance.
	GetRoute(ctx context.Context) (sandboxroute.Route, error)
	// GetState returns a pkg/sandboxstate value and a backend diagnostic reason.
	GetState() (string, string)
	// RequiresTrafficAccessToken reports whether the instance requires a traffic access token.
	RequiresTrafficAccessToken() bool
	// IssueTrafficAccessToken issues a token for the bound instance. OpenKruise
	// requires a handle returned by Infrastructure.GetSandbox with the original
	// lookup scope passed in opts.Namespace, including when that scope is empty.
	IssueTrafficAccessToken(ctx context.Context, opts IssueTrafficAccessTokenOptions) (TrafficAccessToken, error)
	// Pause pauses the bound instance.
	Pause(ctx context.Context, opts PauseOptions) error
	// Resume leaves the handle bound to the observation that confirmed success,
	// including when the instance was already resumed. Describe and Credentials
	// both read that observation.
	Resume(ctx context.Context, opts ResumeOptions) error
	// SaveTimeoutWithPolicy only updates a running instance, including on retries.
	// On success, Describe and Credentials read the same observation: the write
	// result, or the observation used to decide that no update was needed.
	SaveTimeoutWithPolicy(ctx context.Context, opts SaveTimeoutOptions, policy timeout.UpdatePolicy) (TimeoutUpdateResult, error)
	// Kill returns an optional versioned route withdrawal after an accepted deletion.
	Kill(ctx context.Context) (*sandboxroute.Route, error)
	// CreateCheckpoint creates a checkpoint of the bound instance and returns its ID.
	CreateCheckpoint(ctx context.Context, opts CreateCheckpointOptions) (string, error)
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
