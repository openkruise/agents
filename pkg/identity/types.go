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

// Package identity provides an abstraction for issuing identity-aware access tokens
// for sandboxes. It supports both a default random token strategy (community default) and
// an identity provider service that issues tokens via HTTPS (enterprise deployment).
package identity

import (
	"time"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxobservation"
)

// TokenType represents the type of token being requested.
type TokenType string

const (
	// TokenTypePrincipal requests a token for a principal (user or service).
	TokenTypePrincipal TokenType = "Principal"
	// TokenTypeAgent requests a token for an agent sandbox.
	TokenTypeAgent TokenType = "Agent"
)

// TokenKind selects which token an IdentityProvider mints on a given IssueToken
// call. A single provider serves both kinds so enterprise deployments register
// one implementation instead of wiring two separate interfaces.
type TokenKind string

const (
	// TokenKindIDToken requests the ID token that is propagated into the sandbox
	// as a credential. This is the original identity-provider issuance path
	// (IssueSandboxToken and the security-token refresh flow).
	TokenKindIDToken TokenKind = "IDToken"
	// TokenKindAccessToken requests the access token (a JWT) used to reach the
	// sandbox through the sandbox gateway. Callers read the minted token from
	// TokenResponse.AccessToken.
	TokenKindAccessToken TokenKind = "AccessToken"
)

// TokenOptions selects the token to mint and carries policy resolved by the
// caller for this issuance. Providers must not treat RequestedValidity as a
// client-controlled value; sandbox-manager normalizes it before use.
type TokenOptions struct {
	Kind              TokenKind
	RequestedValidity time.Duration
}

const (
	// SecurityMetadataPrefix is the prefix for all security-related annotations.
	SecurityMetadataPrefix = v1alpha1.SecurityMetadataPrefix
	// AgentKeyTokenRefreshStatus is the Sandbox Annotation Key,
	// used to store the JSON serialized result of TokenRefreshStatus.
	AgentKeyTokenRefreshStatus = v1alpha1.AnnotationTokenRefreshStatus
	// AnnotationAgentName is the sandbox Annotation Key whose presence opts the
	// sandbox into the identity provider issuance path. Its value carries the
	// logical agent name that the identity provider uses to mint the security
	// token. An annotation is used instead of a label so the value is free of
	// the 63-char / DNS-label constraints and can express richer content.
	AnnotationAgentName = SecurityMetadataPrefix + "agent-name"
	// AnnotationEnableJwtAuth is the identity package alias of
	// sandboxobservation.AnnotationEnableJWTAuth, the sandbox Annotation Key
	// that opts the sandbox into the JWT traffic-token issuance path. The
	// traffic token is minted during claim or clone only when the sandbox
	// opts in; sandboxobservation defines the accepted values.
	AnnotationEnableJwtAuth = sandboxobservation.AnnotationEnableJWTAuth
)

// TokenRequest represents a request to issue an identity-aware access token.
type TokenRequest struct {
	// TokenType indicates the type of token being requested.
	TokenType TokenType `json:"tokenType"`

	// Principal contains the identity of the requesting entity. Required when TokenType is "Principal".
	Principal *PrincipalInfo `json:"principal,omitempty"`

	// Sandbox contains the sandbox workload metadata. Optional, used when TokenType is "Agent".
	Sandbox *SandboxInfo `json:"sandbox,omitempty"`

	// Metadata contains additional key-value pairs for the token request.
	Metadata map[string]string `json:"metadata,omitempty"`
}

// PrincipalInfo represents the identity of the entity requesting the token.
type PrincipalInfo struct {
	// PrincipalName is the name of the principal (e.g. "third-party-app").
	PrincipalName string `json:"principalName"`
}

// SandboxInfo contains metadata about the sandbox for which a token is being issued.
type SandboxInfo struct {
	// PodName is the Kubernetes pod name backing this sandbox.
	PodName string `json:"podName,omitempty"`

	// PodNamespace is the Kubernetes namespace of the sandbox pod.
	PodNamespace string `json:"podNamespace,omitempty"`

	// SandboxID is the unique identifier of the sandbox (namespace/name/uid format).
	SandboxID string `json:"sandboxId,omitempty"`

	// SandboxName is the name of the sandbox resource.
	SandboxName string `json:"sandboxName,omitempty"`

	// SandboxUID is the UID of the sandbox resource.
	SandboxUID string `json:"sandboxUid,omitempty"`
}

// TokenResponse represents the response from an identity provider.
type TokenResponse struct {
	// RequestID is the unique identifier of this token issuance request.
	RequestID string `json:"requestId"`

	// AccessToken is the issued identity-aware access token.
	AccessToken string `json:"accessToken"`

	// SandboxClientID is the client identifier associated with this sandbox.
	SandboxClientID string `json:"sandboxClientId,omitempty"`

	// AccessTokenExpiration is the expiration time of the access token in RFC3339 format.
	AccessTokenExpiration string `json:"accessTokenExpiration,omitempty"`
}

type TokenRefreshStatus struct {
	// AccessTokenExpiration is the expiration time of the refreshed access token in RFC3339 format
	AccessTokenExpiration string `json:"accessTokenExpiration,omitempty"`

	// AccessTokenIssuedAt is the time the access token was recorded in RFC3339
	// format. Together with AccessTokenExpiration it gives the token lifetime,
	// which the refresh schedule needs for tokens that live shorter than the
	// refresh lead time. It is empty in statuses written by older versions.
	AccessTokenIssuedAt string `json:"accessTokenIssuedAt,omitempty"`
}
