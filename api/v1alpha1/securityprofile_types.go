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
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// FailStrategy determines how an action handles an execution error.
// +kubebuilder:validation:Enum=Allow;Block;Ignore
type FailStrategy string

const (
	// FailStrategyAllow lets the request proceed when the action fails.
	FailStrategyAllow FailStrategy = "Allow"
	// FailStrategyBlock rejects the request when the action fails.
	FailStrategyBlock FailStrategy = "Block"
	// FailStrategyIgnore lets the request proceed when the action fails.
	// It currently behaves the same as FailStrategyAllow.
	FailStrategyIgnore FailStrategy = "Ignore"
)

// PathMatchType enumerates URL path matching strategies.
// +kubebuilder:validation:Enum=Prefix;Exact;Regex
type PathMatchType string

const (
	// PathMatchTypePrefix matches a plain string prefix. It is not
	// path-segment aware; for example, "/api" also matches "/apifoo".
	PathMatchTypePrefix PathMatchType = "Prefix"
	// PathMatchTypeExact requires the request path to equal Value.
	PathMatchTypeExact PathMatchType = "Exact"
	// PathMatchTypeRegex matches the request path against an RE2 regular
	// expression. An invalid expression prevents the profile from compiling.
	PathMatchTypeRegex PathMatchType = "Regex"
)

// DefaultSecurityProfilePriority is used when SecurityProfileSpec.Priority
// is unset. It must match the default marker on that field.
const DefaultSecurityProfilePriority int32 = 1000

// StringMatchType enumerates the matching strategy used by header- and
// query-parameter value matchers.
// +kubebuilder:validation:Enum=Exact;Prefix;Regex
type StringMatchType string

const (
	// StringMatchTypeExact requires the value to equal Value verbatim.
	StringMatchTypeExact StringMatchType = "Exact"
	// StringMatchTypePrefix requires the value to start with Value.
	StringMatchTypePrefix StringMatchType = "Prefix"
	// StringMatchTypeRegex matches the request value against an RE2 regular
	// expression. An invalid expression prevents the profile from compiling.
	StringMatchTypeRegex StringMatchType = "Regex"
)

// PathMatch specifies how to match the request URL path.
type PathMatch struct {
	// Type selects the path matching strategy. Defaults to Prefix.
	// +kubebuilder:default:=Prefix
	Type PathMatchType `json:"type"`
	// Value is the match value. For Regex, it is an RE2 expression.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Value string `json:"value"`
}

// HeaderMatch filters a request by a single header's value.
// Multiple HeaderMatch entries in one RuleMatch are ANDed.
type HeaderMatch struct {
	// Name is the header name (case-insensitive). Restricted to a safe
	// subset of RFC 7230 tchar characters.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9!#$%&'*+\-.^_|~]+$`
	Name string `json:"name"`
	// Type selects the matching strategy. Defaults to Exact.
	// +kubebuilder:default:=Exact
	Type StringMatchType `json:"type,omitempty"`
	// Value is the match operand. For Exact/Prefix it is compared
	// verbatim; for Regex it is interpreted as an RE2 expression.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Value string `json:"value"`
}

// QueryParamMatch filters a request by one URL query parameter.
// Multiple QueryParamMatch entries in one RuleMatch are ANDed.
//
// When a key appears more than once, only its first value is matched.
type QueryParamMatch struct {
	// Name is the case-sensitive query parameter name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9!$&'()*+,\-./:;=?@_~\[\]]+$`
	Name string `json:"name"`
	// Type selects the matching strategy. Defaults to Exact.
	// +kubebuilder:default:=Exact
	Type StringMatchType `json:"type,omitempty"`
	// Value is the match operand. For Exact/Prefix it is compared
	// verbatim against the percent-decoded query value; for Regex it is
	// interpreted as an RE2 expression.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Value string `json:"value"`
}

// RuleMatch is a conjunctive match condition. Multiple RuleMatch entries
// inside a rule's match list are ORed; fields inside one RuleMatch are ANDed.
//
// Domains is required. All other fields further restrict the match.
type RuleMatch struct {
	// Domains lists target host names. Supports "*" (any non-empty domain) and
	// "*.example.com" wildcard prefixes. TLS connections match visible SNI;
	// HTTP requests match Host / authority. Missing SNI never matches.
	//
	// CAUTION: wildcard and specific domains can both match the same request
	// under Default Continue semantics, so rule ordering matters.
	// +kubebuilder:validation:MinItems=1
	Domains []string `json:"domains"`
	// Paths lists URL path matches. Multiple entries are ORed. The query
	// string is excluded from path matching.
	// +optional
	Paths []PathMatch `json:"paths,omitempty"`
	// Methods lists HTTP methods. Multiple entries are ORed.
	// +optional
	// +kubebuilder:validation:items:Enum=GET;HEAD;POST;PUT;PATCH;DELETE;OPTIONS;CONNECT;TRACE
	Methods []string `json:"methods,omitempty"`
	// Ports lists destination ports. Multiple entries are ORed. Omitted or
	// empty ports impose no restriction. TLS connection selection uses the
	// original destination port, with no default.
	//
	// An explicit authority port is used directly. Otherwise, HTTP defaults
	// to 80 and HTTPS defaults to 443. Other schemes have no default port.
	// +optional
	// +kubebuilder:validation:items:Minimum=1
	// +kubebuilder:validation:items:Maximum=65535
	Ports []int32 `json:"ports,omitempty"`
	// Schemes lists request schemes, such as "http" and "https". Multiple
	// entries are ORed, and matching is case-insensitive.
	// +optional
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=32
	// +kubebuilder:validation:items:Pattern=`^[a-zA-Z][a-zA-Z0-9+\-.]*$`
	Schemes []string `json:"schemes,omitempty"`
	// Headers lists header matches; multiple entries are ANDed.
	// +optional
	Headers []HeaderMatch `json:"headers,omitempty"`
	// QueryParams lists URL query parameter matches. Multiple entries are
	// ANDed. Values are percent-decoded before matching.
	// +optional
	QueryParams []QueryParamMatch `json:"queryParams,omitempty"`
}

// BlockAction configures the response returned to the client when a
// Block action fires.
type BlockAction struct {
	// StatusCode is the HTTP status returned to the client.
	// +kubebuilder:default:=403
	// +kubebuilder:validation:Minimum=100
	// +kubebuilder:validation:Maximum=599
	StatusCode int32 `json:"statusCode,omitempty"`
	// Body is an optional response body sent verbatim to the client.
	// +optional
	Body *string `json:"body,omitempty"`
}

// ActionCondition is an optional pre-condition that gates action execution.
// The action only fires when the specified header matches the pattern.
type ActionCondition struct {
	// Header is the request header name to inspect.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9!#$%&'*+\-.^_|~]+$`
	Header string `json:"header"`
	// Pattern is an RE2 regex evaluated against the header value.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Pattern string `json:"pattern"`
}

// TokenTransformationType identifies a credential transformation strategy.
// +kubebuilder:validation:Enum=ApiKey;AliyunSTS;OAuth2
type TokenTransformationType string

const (
	// TokenTransformationTypeApiKey applies an API-key-compatible header
	// transformation.
	TokenTransformationTypeApiKey TokenTransformationType = "ApiKey"
	// TokenTransformationTypeAliyunSTS replaces the credentials in an Aliyun
	// SDK request and recomputes its signature.
	TokenTransformationTypeAliyunSTS TokenTransformationType = "AliyunSTS"
	// TokenTransformationTypeOAuth2 brokers OAuth operations through a
	// credential provider without exposing its real credentials to the workload.
	TokenTransformationTypeOAuth2 TokenTransformationType = "OAuth2"
)

// CredentialRefKind identifies a deprecated credential source type.
// +kubebuilder:validation:Enum=Secret;CredentialProvider
type CredentialRefKind string

const (
	// CredentialRefKindSecret identifies a Kubernetes Secret source.
	//
	// Deprecated: use CredentialRef.Secret instead.
	CredentialRefKindSecret CredentialRefKind = "Secret"
	// CredentialRefKindCredentialProvider identifies an external credential
	// provider source.
	//
	// Deprecated: use CredentialRef.CredentialProvider instead.
	CredentialRefKindCredentialProvider CredentialRefKind = "CredentialProvider" // #nosec G101 -- not a credential
)

// ExtensionProviderRef references a named provider.
type ExtensionProviderRef struct {
	// Name identifies the provider.
	// It is required and has no default.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`
}

// CredentialRef identifies the credential source for a token transformation.
// Exactly one typed source, or the deprecated Kind and Name fields, must be
// set. Typed and deprecated fields must not be combined.
type CredentialRef struct {
	// Secret references credentials stored in a Kubernetes Secret.
	// +optional
	Secret *SecretCredentialRef `json:"secret,omitempty"`
	// CredentialProvider fetches credentials from an external provider.
	// +optional
	CredentialProvider *CredentialProviderRef `json:"credentialProvider,omitempty"`

	// Kind identifies the deprecated credential source type.
	// Deprecated: use Secret or CredentialProvider.
	// +optional
	Kind CredentialRefKind `json:"kind,omitempty"`
	// Name identifies the deprecated credential source.
	// Deprecated: use Secret or CredentialProvider.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name,omitempty"`
	// Namespace is used by deprecated Secret references. It is ignored by
	// deprecated CredentialProvider references.
	// Deprecated: use Secret.Namespace instead.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Namespace string `json:"namespace,omitempty"`
}

// SecretCredentialRef references credentials stored in a Kubernetes Secret.
// The expected data keys depend on the transformation:
//
//	Header transformations and legacy ApiKey mode: "apiKey"
//	AliyunSTS mode:                              "accessKeyId", "accessKeySecret", "securityToken"
type SecretCredentialRef struct {
	// Name is the Secret name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// Namespace is the Secret namespace. When omitted, a SecurityProfile uses
	// its own namespace and a GlobalSecurityProfile uses the selected Pod's
	// namespace.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Namespace string `json:"namespace,omitempty"`
}

// CredentialProviderRef identifies an external credential provider.
type CredentialProviderRef struct {
	// Name is the provider name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// Namespace is reserved for namespace-scoped provider lookup. It is
	// currently ignored.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Namespace string `json:"namespace,omitempty"`
	// Parameters supplies values rendered into the provider request's
	// extraMetadata field.
	// +optional
	Parameters map[string]ValueSource `json:"parameters,omitempty"`
}

// MCPToolPolicyRule defines one allow or deny rule for an MCP tool call.
type MCPToolPolicyRule struct {
	// Method is the JSON-RPC method. Only "tools/call" is currently enforced;
	// other methods pass through without policy evaluation.
	// +kubebuilder:validation:MinLength=1
	Method string `json:"method"`
	// ToolNames lists values matched against params.name. Multiple entries are
	// ORed. An empty list matches any tool name.
	// +optional
	ToolNames []string `json:"toolNames,omitempty"`
	// Action determines whether the matching tool call is allowed or denied.
	// +kubebuilder:validation:Enum=allow;deny
	Action string `json:"action"`
}

// MCPDenyResponse configures the response returned when MCP ACL denies a request.
type MCPDenyResponse struct {
	// StatusCode is the HTTP status returned to the client. Defaults to 403.
	// +kubebuilder:default:=403
	// +kubebuilder:validation:Minimum=100
	// +kubebuilder:validation:Maximum=599
	StatusCode int32 `json:"statusCode,omitempty"`
	// Body is the optional response body sent to the client.
	// +optional
	Body string `json:"body,omitempty"`
}

// MCPToolPolicySpec defines access control for MCP tool calls. Rules are
// evaluated in order, and the first match determines the result.
type MCPToolPolicySpec struct {
	// DefaultAction is the decision applied when no rule matches.
	// Defaults to "deny" (whitelist mode); set "allow" for blacklist mode.
	// +kubebuilder:validation:Enum=allow;deny
	// +kubebuilder:default:=deny
	DefaultAction string `json:"defaultAction"`
	// UnsupportedVersionAction determines how a tools/call request with a
	// missing or unsupported MCP-Protocol-Version header is handled. "deny"
	// rejects the request, while "passthrough" skips policy evaluation.
	// +kubebuilder:validation:Enum=deny;passthrough
	// +kubebuilder:default:=deny
	// +optional
	UnsupportedVersionAction string `json:"unsupportedVersionAction,omitempty"`
	// DenyResponse configures the HTTP response when a tool is denied.
	// +optional
	DenyResponse *MCPDenyResponse `json:"denyResponse,omitempty"`
	// Rules are evaluated in order. First match wins.
	// +kubebuilder:validation:MinItems=1
	Rules []MCPToolPolicyRule `json:"rules"`
}

// ApiKeyConfig configures an ApiKey transformation in one of two modes.
// When TargetHeaders is set, selector mode takes precedence: TargetHeaders
// selects the request headers and Value produces the replacement value for
// every selected header; When, TargetHeader, and ValueTemplate are ignored.
// Otherwise, the legacy single-header mode uses When, TargetHeader, and
// ValueTemplate, and ignores Value.
type ApiKeyConfig struct {
	// When gates the legacy single-header mode on a matching request header.
	// It is used only when TargetHeaders is omitted and is otherwise ignored.
	// +optional
	When *ActionCondition `json:"when,omitempty"`
	// TargetHeader selects the request header replaced by the legacy
	// single-header mode. It is used only when TargetHeaders is omitted and is
	// otherwise ignored. When omitted in legacy mode, implementations preserve
	// the legacy behavior of targeting Authorization.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9!#$%&'*+\-.^_|~]+$`
	TargetHeader string `json:"targetHeader,omitempty"`
	// ValueTemplate renders the replacement value in the legacy single-header
	// mode. It is used only when TargetHeaders is omitted and is otherwise
	// ignored.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	ValueTemplate string `json:"valueTemplate,omitempty"`
	// TargetHeaders enables selector mode and selects the request headers to
	// replace. When set, Value supplies the value for every selected header and
	// When, TargetHeader, and ValueTemplate are ignored.
	// +optional
	TargetHeaders *TokenTransformationHeaderSelector `json:"targetHeaders,omitempty"`
	// Value produces the replacement value for every header selected by
	// TargetHeaders. It is used only when TargetHeaders is set and is otherwise
	// ignored. Its Cel branch must return a string and may read request, pod,
	// profile, rule, inputs, token, header.name, and header.value. Its Template
	// branch may read Request, Pod, Profile, Rule, Inputs, Token, and Header.
	// +optional
	Value *ValueSource `json:"value,omitempty"`
}

// TokenTransformationHeaderSelector selects request headers. Exactly one of
// Names or Cel must be set.
type TokenTransformationHeaderSelector struct {
	// Names is a static set of request header names. Every selected header uses
	// the same value rule.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9!#$%&'*+\-.^_|~]+$`
	Names []string `json:"names,omitempty"`
	// Cel selects request header names dynamically and must return a
	// list<string>. The expression may read the request, Pod, profile, rule,
	// and inputs context, but not the retrieved token.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Cel *string `json:"cel,omitempty"`
}

// TokenTransformationAction rewrites credentials on an outgoing request.
type TokenTransformationAction struct {
	// Disabled skips the action without removing its configuration.
	// +optional
	// +kubebuilder:default:=false
	Disabled bool `json:"disabled,omitempty"`
	// FailStrategy controls behavior when the transformation fails.
	// Defaults to Block (fail closed).
	// +optional
	// +kubebuilder:default:=Block
	FailStrategy FailStrategy `json:"failStrategy,omitempty"`
	// Type discriminates the transformation strategy. Defaults to ApiKey.
	// +optional
	// +kubebuilder:default:=ApiKey
	Type TokenTransformationType `json:"type,omitempty"`
	// CredentialRef identifies the credential source.
	CredentialRef CredentialRef `json:"credentialRef"`
	// OAuth2 declares the endpoint operation and optional response extensions.
	// It is required for OAuth2 and must be omitted for other transformations.
	// OAuth2 uses a CredentialProvider reference and the Block failure strategy.
	//
	// Examples:
	//
	// The following example creates a device authorization session or reuses an
	// existing authorization confirmed by the credential service:
	//
	//     oauth2:
	//       operation:
	//         deviceAuthorization: {}
	//
	// The following example processes token grants and adds application response
	// fields. allowedGrantTypes is optional; omitted or empty adds no policy
	// restriction beyond protocol and credential-service support. customResponse
	// is alongside operation, and its success fields apply only to Token:
	//
	//     oauth2:
	//       operation:
	//         token:
	//           allowedGrantTypes:
	//           - urn:ietf:params:oauth:grant-type:device_code
	//           - refresh_token
	//       customResponse:
	//         success: {code: 0}
	//         error: {code: 20050}
	//         authorizationRequired: {code: 20026}
	//
	// The following example injects a Bearer credential into a resource request.
	// customResponse extends only errors generated by EPE; upstream business
	// responses pass through unchanged:
	//
	//     oauth2:
	//       operation:
	//         resource: {}
	//       customResponse:
	//         authorizationRequired: {code: 99991663}
	// +optional
	OAuth2 *OAuth2Config `json:"oauth2,omitempty"`

	// ApiKey configures an ApiKey transformation. It is required for ApiKey and
	// ignored for AliyunSTS. When targetHeaders is set, targetHeaders and value
	// take precedence and when, targetHeader, and valueTemplate are ignored.
	// Otherwise, the legacy when, targetHeader, and valueTemplate fields apply
	// and value is ignored.
	//
	// Examples:
	//
	// The following example writes the same rendered token value to two fixed
	// request headers:
	//
	//     apiKey:
	//       targetHeaders:
	//         names:
	//         - authorization
	//         - x-backend-authorization
	//       value:
	//         template: "Bearer {{ .Token }}"
	//
	// The following example selects every existing request header whose value
	// is the token placeholder and replaces each matched value with the token:
	//
	//     apiKey:
	//       targetHeaders:
	//         cel: |
	//           request.headers.filter(
	//             name,
	//             request.headers[name] == "${AGENTIO_TOKEN}"
	//           )
	//       value:
	//         template: "{{ .Token }}"
	// +optional
	ApiKey *ApiKeyConfig `json:"apiKey,omitempty"`
}

// HTTPCalloutHeaders configures header disclosure for one callout phase.
type HTTPCalloutHeaders struct {
	// Enabled sends headers when true. Defaults to false. When false, Filter
	// has no effect. Request metadata such as authority, path, and content
	// type remains part of the invocation regardless of this setting.
	// +optional
	// +kubebuilder:default:=false
	Enabled bool `json:"enabled,omitempty"`
	// Filter selects the headers sent when Enabled is true. Omission sends
	// every header, including credentials and cookies. When present, exactly
	// one non-empty list must be set; an empty filter is invalid.
	// +optional
	Filter *HTTPCalloutHeaderFilter `json:"filter,omitempty"`
}

// HTTPCalloutHeaderFilter selects headers for disclosure. Exactly one list
// must be set. The CRD does not enforce this cross-field constraint.
type HTTPCalloutHeaderFilter struct {
	// AllowList names the only headers sent. Header names are case-insensitive.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9!#$%&'*+\-.^_|~]+$`
	AllowList []string `json:"allowList,omitempty"`
	// DenyList names the headers omitted. Header names are case-insensitive.
	// Credentials are sent unless explicitly excluded.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9!#$%&'*+\-.^_|~]+$`
	DenyList []string `json:"denyList,omitempty"`
}

// HTTPCalloutBody configures complete-body disclosure for one callout phase.
type HTTPCalloutBody struct {
	// Enabled buffers and sends the complete body when true. The callout then
	// runs after buffering, instead of at the headers phase. Defaults to false.
	// An empty body is valid. Bodies must be valid UTF-8 and fit within
	// MaxBytes; they are never truncated. In the response phase, only the
	// response body is sent.
	// +optional
	// +kubebuilder:default:=false
	Enabled bool `json:"enabled,omitempty"`
	// MaxBytes limits the body disclosed in this phase. Defaults to 1 MiB and
	// may not exceed 8 MiB. Oversized content is an execution failure, not
	// truncated input. This has no effect when Enabled is false and does not
	// configure Envoy's buffering limit or the provider's decision-response
	// size limit.
	// +optional
	// +kubebuilder:default:=1048576
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=8388608
	MaxBytes int64 `json:"maxBytes,omitempty"`
}

// HTTPCalloutPhase configures one request or response callout. The enclosing
// field's presence enables the phase; an empty object invokes the provider with
// metadata only. Omitting the field disables that phase.
type HTTPCalloutPhase struct {
	// Headers controls header disclosure. Omission disables header disclosure.
	// +optional
	Headers *HTTPCalloutHeaders `json:"headers,omitempty"`
	// Body controls body disclosure. Omission disables body disclosure.
	// +optional
	Body *HTTPCalloutBody `json:"body,omitempty"`
}

// HTTPCalloutAction delegates request or response processing to a named HTTP
// callout provider. At least one phase must be enabled; the CRD does not enforce
// this cross-field constraint.
type HTTPCalloutAction struct {
	// Provider identifies the HTTP callout provider. The provider owns the
	// URL, timeout, TLS, and decision-response size limit. A missing, unavailable,
	// or wrong-type provider is an execution failure handled by FailStrategy;
	// no other provider is used as a fallback.
	Provider ExtensionProviderRef `json:"provider"`
	// Request enables a callout before the request is forwarded upstream.
	// +optional
	Request *HTTPCalloutPhase `json:"request,omitempty"`
	// Response enables a callout on the upstream response. Its invocation
	// includes request correlation metadata, but no request headers or body.
	// +optional
	Response *HTTPCalloutPhase `json:"response,omitempty"`
	// FailStrategy controls execution failures, including provider lookup,
	// transport, timeout, body-disclosure, and protocol errors. Defaults to
	// Block. Allow and Ignore skip the failed callout's mutations and continue.
	// A valid immediate response from the provider is always honored.
	// +optional
	// +kubebuilder:default:=Block
	FailStrategy FailStrategy `json:"failStrategy,omitempty"`
}

// AuditBody configures the body sent to an audit webhook. JSON and Text are
// mutually exclusive. When both are omitted, the request has an empty body.
type AuditBody struct {
	// JSON is a structured body. String values are rendered as Go templates;
	// other values are preserved. The content type is application/json.
	//
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	JSON *runtime.RawExtension `json:"json,omitempty"`
	// Text is a Go template rendered as a text/plain body.
	//
	// +optional
	// +kubebuilder:validation:MaxLength=8192
	Text *string `json:"text,omitempty"`
}

// AuditHeader defines one HTTP header on an audit request.
type AuditHeader struct {
	// Name is the header name. Restricted to a safe subset of RFC 7230
	// tchar characters.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9!#$%&'*+\-.^_|~]+$`
	Name string `json:"name"`
	// Value is a Go template that renders the header value.
	// +kubebuilder:validation:MaxLength=2048
	Value string `json:"value"`
}

// AuditRequest describes the HTTP request shape.
type AuditRequest struct {
	// Method is the HTTP request method. Defaults to POST.
	// +optional
	// +kubebuilder:default:=POST
	// +kubebuilder:validation:Enum=POST;PUT;PATCH
	Method string `json:"method,omitempty"`
	// Headers are appended to the request after the default Content-Type
	// header.
	// +optional
	Headers []AuditHeader `json:"headers,omitempty"`
	// Body configures the request body. When omitted, the request has an empty
	// body.
	// +optional
	Body *AuditBody `json:"body,omitempty"`
}

// AuditWebhook configures an HTTP or HTTPS audit destination. Templates may
// reference Request, Pod, Profile, Rule, Inputs, Result, Response, Matched,
// and MatchedCriteria from the audit context.
type AuditWebhook struct {
	// URL is an absolute HTTP or HTTPS URL rendered as a Go template. The
	// event is dropped if rendering fails or the rendered URL is invalid.
	//
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	URL string `json:"url"`
	// Request configures the HTTP request. When omitted, a POST request with an
	// empty body is sent.
	// +optional
	Request *AuditRequest `json:"request,omitempty"`
	// Timeout limits each HTTP attempt. Defaults to 2s and must be between
	// 500ms and 30s.
	// +optional
	// +kubebuilder:default:="2s"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('500ms') && duration(self) <= duration('30s')",message="timeout must be between 500ms and 30s"
	Timeout *metav1.Duration `json:"timeout,omitempty"`
}

// AuditAction defines an asynchronous audit event. Audit processing does not
// change the request result.
//
// Audit actions may be configured at two levels:
//   - SecurityProfileSpec.Audit: profile-wide defaults applied to every
//     matched rule.
//   - SecurityRuleActions.Audit: per-rule overrides. When non-empty, the
//     spec-level list is suppressed for that rule's matches.
//
// Each action is evaluated for every matching rule. An empty When expression
// always matches.
type AuditAction struct {
	// Name uniquely identifies this action within its containing list.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
	// When is a CEL expression that determines whether the event is emitted.
	// It must evaluate to a boolean. An empty expression evaluates to true.
	//
	// A compilation error prevents the profile from compiling. A runtime
	// evaluation error drops the event.
	//
	// Available variables:
	//   result   string                  one of passthrough/mutated/blocked/bypassed/error
	//   request  map<string, dyn>        host, port, path, method, scheme, headers, queryParams
	//   pod      map<string, dyn>        name, namespace, ip, labels
	//   profile  map<string, string>     name, namespace
	//   rule     map<string, string>     name (the matched rule's name)
	//   inputs   map<string, dyn>        profile-scoped inputs
	//   response map<string, dyn>        status
	//
	// Examples:
	//   result == "blocked"
	//   result in ["blocked", "bypassed"]
	//   pod.labels["team"] == "fraud" && result != "passthrough"
	//   rule.name.startsWith("pii-")
	//
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	When string `json:"when,omitempty"`
	// Webhook is the destination for this action.
	Webhook *AuditWebhook `json:"webhook"`
}

// TLSActionType identifies a TLS connection action.
// +kubebuilder:validation:Enum=Deny;Passthrough
type TLSActionType string

const (
	// TLSActionDeny rejects the connection without terminating TLS.
	TLSActionDeny TLSActionType = "Deny"
	// TLSActionPassthrough forwards the connection without decrypting TLS.
	TLSActionPassthrough TLSActionType = "Passthrough"
)

// TLSAction configures an explicit TLS connection rule.
type TLSAction struct {
	// Action is required and has no default. Deny rejects the connection;
	// it does not promise an HTTP response or a specific TLS alert.
	// Passthrough forwards without decryption or HTTP rule processing.
	// Both actions stop further TLS rule selection and skip remaining TCPRules.
	Action TLSActionType `json:"action"`
}

// SecurityRuleActions defines the actions executed by one matching rule.
// TLS marks an explicit connection rule; Passthrough may select Proxy.
// All TLS actions are mutually exclusive with HTTP inspection or mutation actions
// and rule-level Audit. Bypass false is equivalent to omission.
// HTTP actions run in order until a terminal decision: Block, MCPToolPolicy,
// HeaderManipulation, HTTPCallout, TokenTransformation, Proxy, then Bypass.
// Block and a denying MCPToolPolicy reject the request. Proxy and Bypass
// preserve earlier mutations and skip all remaining HTTP rules and TCPRules
// across matching profiles. Audit runs asynchronously after request resolution.
// +kubebuilder:validation:XValidation:rule="!has(self.proxy) || !has(self.block)",message="proxy cannot be combined with block"
type SecurityRuleActions struct {
	// TLS selects a connection action using visible SNI and the original
	// destination port. This rule does not participate in HTTP processing.
	// +optional
	TLS *TLSAction `json:"tls,omitempty"`
	// Block is a terminal action that returns a configured HTTP response
	// to the client without forwarding upstream.
	// +optional
	Block *BlockAction `json:"block,omitempty"`
	// Bypass runs last in every HTTP rule. Block or a denying MCPToolPolicy
	// still rejects the request. Bypass preserves earlier mutations, forwards
	// the request and skips remaining HTTP rules and TCPRules across profiles.
	// Independent platform authorization still applies. False is equivalent
	// to omission.
	// +optional
	Bypass bool `json:"bypass,omitempty"`
	// TokenTransformation rewrites request credentials.
	// Non-terminal.
	// +optional
	TokenTransformation *TokenTransformationAction `json:"tokenTransformation,omitempty"`
	// MCPToolPolicy defines inline MCP tool access control rules.
	// Non-terminal when the policy allows; terminal (like Block) when
	// denied.
	// +optional
	MCPToolPolicy *MCPToolPolicySpec `json:"mcpToolPolicy,omitempty"`
	// HeaderManipulation sets or removes plaintext request headers.
	// Non-terminal. Values are stored verbatim — use TokenTransformation
	// for credentials.
	// +optional
	HeaderManipulation *HeaderManipulationAction `json:"headerManipulation,omitempty"`
	// HTTPCallout delegates the request, the upstream response, or both to a
	// named HTTP callout provider. Non-terminal unless the provider returns an
	// immediate response or a fail-closed error occurs. For example:
	//
	//     httpCallout:
	//       provider:
	//         name: content-scanner
	//       request:
	//         headers:
	//           enabled: true
	//           filter:
	//             allowList: [content-type, x-request-id]
	//         body:
	//           enabled: true
	//           maxBytes: 1048576
	//       failStrategy: Block
	// +optional
	HTTPCallout *HTTPCalloutAction `json:"httpCallout,omitempty"`
	// Proxy selects an unauthenticated upstream proxy for HTTP/HTTPS
	// requests. HTTPS origins require gateway TLS termination before HTTP
	// inspection. Proxy preserves earlier mutations and skips all remaining
	// HTTP rules and TCPRules across matching profiles. Bypass in the same
	// HTTP rule is redundant. Place required denials before Proxy.
	// Explicit client proxy requests, client CONNECT tunnels and Sandbox
	// inline rules are unsupported.
	// With explicit TLS Passthrough, Proxy instead selects a connection-level
	// HTTP/HTTPS CONNECT tunnel to the origin, carrying client TLS unchanged.
	// HTTP, body, and MCP inspection or modification are unavailable in this mode.
	// In both modes, remaining TCPRules are skipped for both the origin and
	// proxy. Earlier terminal decisions and independent platform restrictions
	// still apply.
	// +optional
	Proxy *ProxyAction `json:"proxy,omitempty"`
	// Audit lists rule-specific audit actions. A non-empty list replaces the
	// profile-level Audit list for this rule. An empty list inherits the
	// profile-level list.
	// +optional
	// +listType=map
	// +listMapKey=name
	Audit []AuditAction `json:"audit,omitempty"`
}

// ProxyAction selects an upstream proxy for the matched destination.
// Proxy failures must not fall back to a direct connection. The proxy resolves
// target domains; HTTP(S) proxy authorization is never sent or forwarded.
// The gateway resolves a proxy domain only to connect
// to the proxy; pinning the actual proxy IP is a data-plane runtime concern,
// not user configuration. Proxy TLS and client-to-origin TLS are independent.
type ProxyAction struct {
	// URL is an absolute HTTP or HTTPS forward-proxy URL with an explicit
	// port (1-65535). Hosts may be DNS names, IPv4, or bracketed IPv6.
	// Admission checks only the string length and HTTP(S) scheme prefix.
	// Consumers must validate the complete URL before using it.
	// Userinfo, business paths, queries, and fragments are forbidden; a root
	// slash is accepted. HTTPS proxies require certificate verification.
	// The scheme, never the port, determines whether the proxy requires TLS
	// (require_tls in consumers); http://proxy:443 is plaintext to the proxy,
	// while https://proxy:80 requires TLS to the proxy.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^(?i:https?)://`
	URL string `json:"url"`
}

// HeaderManipulationAction sets or removes plaintext request headers on
// matching egress requests. Non-terminal. An action with neither set nor
// remove entries performs no mutation.
//
// SECURITY: values are stored verbatim in the enclosing object. Use
// TokenTransformation with a CredentialRef for credentials.
type HeaderManipulationAction struct {
	// Set adds or replaces headers. An existing header with the same
	// name is replaced.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	Set []HeaderValue `json:"set,omitempty"`
	// Remove lists header names to strip from the request before it is
	// forwarded upstream. Names must be lowercase; header names are
	// case-insensitive on the wire. A name may not appear in both Set and
	// Remove.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9!#$%&'*+\-.^_|~]+$`
	Remove []string `json:"remove,omitempty"`
}

// HeaderValue is one plaintext header assignment.
type HeaderValue struct {
	// Name is the header name. It must be lowercase so that the list map
	// key matches HTTP's case-insensitive header semantics; the data plane
	// emits it verbatim. Restricted to a safe lowercase subset of RFC 7230
	// tchar characters.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[a-z0-9!#$%&'*+\-.^_|~]+$`
	Name string `json:"name"`
	// Value is stored and injected verbatim. NOT for credentials.
	// +kubebuilder:validation:MaxLength=2048
	Value string `json:"value"`
}

// SecurityRule is one entry in the ordered rule chain.
//
// During TLS connection selection, the first matching rule decides: explicit
// TLS rules allow only domains and ports in each match entry, and deny or
// pass through matched connections. HTTP rules select TLS termination when the matching entry
// has no schemes or includes https. HTTP-only conditions are deferred.
// During HTTP processing, every matching HTTP rule executes until an action terminates the
// request. Earlier mutations are preserved by Proxy and Bypass and discarded
// by Block. A wildcard match does not prevent later, more specific rules from
// matching.
// Consumers validate the TLS match-field restriction; the CRD does not enforce
// it across the unbounded rule and match lists.
type SecurityRule struct {
	// Name uniquely identifies the rule within the profile. Used in
	// metrics and events.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// Match lists match conditions. Multiple entries are ORed.
	// +kubebuilder:validation:MinItems=1
	Match []RuleMatch `json:"match"`
	// Actions configures the actions executed when this rule matches.
	Actions SecurityRuleActions `json:"actions"`
}

// ValueSource produces one configuration value. Exactly one of Value, Cel, or
// Template must be set. Value and Template produce strings. The containing
// field documents the evaluation context and required result type for Cel.
type ValueSource struct {
	// Value is a static string emitted verbatim.
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	Value *string `json:"value,omitempty"`
	// Cel is a CEL expression evaluated in the context documented by the
	// containing field.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Cel *string `json:"cel,omitempty"`
	// Template is a Go template evaluated in the context documented by the
	// containing field. Its rendered output is the value.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	Template *string `json:"template,omitempty"`
}

// ConfigMapInputRef references a ConfigMap whose data supplies input values.
type ConfigMapInputRef struct {
	// Name is the ConfigMap name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// Namespace is the ConfigMap namespace. When omitted, a SecurityProfile
	// uses its own namespace. A GlobalSecurityProfile must set this field.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace,omitempty"`
}

// SecurityProfileInput defines one named input source. Exactly one of
// ConfigMap or Inline must be set.
type SecurityProfileInput struct {
	// Name uniquely identifies this input within the profile.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
	// ConfigMap sources the input values from a ConfigMap's data.
	// +optional
	ConfigMap *ConfigMapInputRef `json:"configMap,omitempty"`
	// Inline declares the input values directly in the profile.
	// +optional
	Inline map[string]string `json:"inline,omitempty"`
}

// TCPActionType identifies a gateway destination authorization decision.
// +kubebuilder:validation:Enum=Allow;Deny
type TCPActionType string

const (
	// TCPActionAllow permits the destination and stops TCP rule evaluation.
	TCPActionAllow TCPActionType = "Allow"
	// TCPActionDeny rejects the destination and stops TCP rule evaluation.
	TCPActionDeny TCPActionType = "Deny"
)

// TCPRule is one entry in the ordered gateway destination rule chain.
// The first matching rule across applicable profiles decides; an unmatched
// destination is allowed only after the entire chain has been evaluated.
type TCPRule struct {
	// Name uniquely identifies the rule within the profile.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// Match lists alternative conditions. Each entry matches a destination
	// address and port. An empty entry matches every destination.
	// +kubebuilder:validation:MinItems=1
	Match []TCPMatch `json:"match"`
	// Action is required and has no default. Allow permits the destination;
	// Deny rejects it. Both stop evaluation of all remaining TCP rules.
	Action TCPActionType `json:"action"`
}

// TCPMatch matches a forwarding destination IP address and port.
// CIDRs, FQDNs, Services and Workloads contribute addresses to a single set.
// Omitting all address conditions matches any address. A configured target
// that resolves to no addresses matches nothing. The port must also match.
// Sandbox annotations support only CIDRs and Ports.
type TCPMatch struct {
	// CIDRs lists IPv4 or IPv6 addresses or networks. A single address matches
	// only that address (IPv4 /32 or IPv6 /128). Consumers validate address syntax.
	// +optional
	CIDRs []string `json:"cidrs,omitempty"`
	// FQDNs lists exact DNS names whose resolved IP addresses match.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	FQDNs []string `json:"fqdns,omitempty"`
	// Services selects Service and endpoint IP addresses. The namespace defaults
	// to the profile namespace or the root namespace for global profiles.
	// +optional
	// +kubebuilder:validation:MinItems=1
	Services []TrafficPolicyServiceRef `json:"services,omitempty"`
	// Workloads selects Pod IP addresses by namespace and labels.
	// +optional
	// +kubebuilder:validation:MinItems=1
	Workloads []TrafficPolicyWorkloadRef `json:"workloads,omitempty"`
	// Ports lists destination ports. Entries are ORed. An omitted or empty
	// list matches any port.
	// +optional
	// +kubebuilder:validation:items:Minimum=1
	// +kubebuilder:validation:items:Maximum=65535
	Ports []int32 `json:"ports,omitempty"`
}

// SecurityProfileSpec defines gateway TLS, HTTP, and TCP destination policy for selected Pods.
type SecurityProfileSpec struct {
	// Selector chooses the Pods to which this profile applies. An empty
	// selector matches every Pod in scope.
	Selector metav1.LabelSelector `json:"selector"`
	// Priority determines evaluation order when multiple profiles match a Pod.
	// Lower values run first. Ties are resolved by creation time, name, and
	// namespace. Defaults to DefaultSecurityProfilePriority.
	// +optional
	// +kubebuilder:default:=1000
	// +kubebuilder:validation:Minimum=0
	Priority *int32 `json:"priority,omitempty"`
	// Inputs defines named values available to CEL expressions and Go
	// templates in this profile.
	// +optional
	// +listType=map
	// +listMapKey=name
	Inputs []SecurityProfileInput `json:"inputs,omitempty"`
	// Rules is the ordered rule chain. TLS selection uses the first matching
	// rule; HTTP processing accumulates matching HTTP rules until a terminal
	// action. Rules from matching profiles are combined in profile evaluation
	// order. Requests without a terminal decision continue to TCPRules.
	// +optional
	// +listType=map
	// +listMapKey=name
	Rules []SecurityRule `json:"rules,omitempty"`
	// TCPRules authorizes forwarding destinations at the egress gateway.
	// Evaluate profiles in priority order. Within each profile, evaluate
	// applicable application Rules before TCPRules. HTTP Block, Proxy and
	// Bypass and explicit TLS Passthrough and Deny skip remaining TCPRules.
	// Header and token changes alone allow evaluation to continue. The first
	// matching TCP rule ends evaluation across profiles. If no profile makes
	// a decision, the default is allow.
	//
	// HTTP Proxy and TLS Passthrough with Proxy skip remaining TCPRules for
	// both the origin and proxy. Earlier terminal denials still stand.
	// Independent gateway restrictions and sandbox TrafficPolicy still apply.
	//
	// The native gateway rejects inspected TLS with missing or malformed SNI
	// and closes connections on protocol detection timeout. Raw TCP and
	// unmatched TLS with valid SNI use the original destination.
	// HTTP requests forwarded without an upstream proxy, including those
	// after gateway TLS termination, use the resolved forwarding IP and port.
	// For non-HTTP traffic after TLS termination, the gateway resolves the
	// outer SNI and checks the resulting IP and original port against TCPRules.
	// A statically configured endpoint keeps its original address.
	// For example, in an IPv4 deployment:
	//
	//     tcpRules:
	//     - name: allow-database
	//       match:
	//       - cidrs: ["10.20.0.0/16"]
	//         ports: [5432]
	//       action: Allow
	//     - name: deny-other-ipv4
	//       match:
	//       - cidrs: ["0.0.0.0/0"]
	//       action: Deny
	// +optional
	// +listType=map
	// +listMapKey=name
	TCPRules []TCPRule `json:"tcpRules,omitempty"`
	// Audit defines the audit actions inherited by rules that do not configure
	// their own Audit list. Applies only to HTTP rules, never TLS rules.
	// +optional
	// +listType=map
	// +listMapKey=name
	Audit []AuditAction `json:"audit,omitempty"`
}

// Standard SecurityProfile condition types.
const (
	// SecurityProfileConditionAccepted indicates the spec passed validation
	// and the rule chain compiled successfully.
	SecurityProfileConditionAccepted = "Accepted"
	// SecurityProfileConditionResolvedRefs indicates every referenced object
	// required by the profile was found and is accessible.
	SecurityProfileConditionResolvedRefs = "ResolvedRefs"
	// SecurityProfileConditionProgrammed indicates the profile was accepted
	// and is eligible for distribution to the data plane.
	SecurityProfileConditionProgrammed = "Programmed"
)

// SecurityProfileStatus captures the observed state of a SecurityProfile.
type SecurityProfileStatus struct {
	// ObservedGeneration is the .metadata.generation last reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Conditions summarizes the profile's current state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=sp
// +kubebuilder:printcolumn:name="Programmed",type="string",JSONPath=`.status.conditions[?(@.type=="Programmed")].status`
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:printcolumn:name="Accepted",type="string",JSONPath=`.status.conditions[?(@.type=="Accepted")].status`,priority=1
// +kubebuilder:printcolumn:name="ResolvedRefs",type="string",JSONPath=`.status.conditions[?(@.type=="ResolvedRefs")].status`,priority=1
//
// SecurityProfile defines namespaced TLS, HTTP, and TCP destination policy for selected Pods.
type SecurityProfile struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +optional
	Spec SecurityProfileSpec `json:"spec,omitempty"`
	// +optional
	Status SecurityProfileStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
//
// SecurityProfileList contains a list of SecurityProfile.
type SecurityProfileList struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SecurityProfile `json:"items"`
}

// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=gsp
// +kubebuilder:printcolumn:name="Programmed",type="string",JSONPath=`.status.conditions[?(@.type=="Programmed")].status`
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:printcolumn:name="Accepted",type="string",JSONPath=`.status.conditions[?(@.type=="Accepted")].status`,priority=1
// +kubebuilder:printcolumn:name="ResolvedRefs",type="string",JSONPath=`.status.conditions[?(@.type=="ResolvedRefs")].status`,priority=1
//
// GlobalSecurityProfile defines cluster-scoped TLS, HTTP, and TCP destination policy for
// selected Pods in all namespaces. Global and namespaced profiles share the
// same priority ordering.
type GlobalSecurityProfile struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +optional
	Spec SecurityProfileSpec `json:"spec,omitempty"`
	// +optional
	Status SecurityProfileStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
//
// GlobalSecurityProfileList contains a list of GlobalSecurityProfile.
type GlobalSecurityProfileList struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GlobalSecurityProfile `json:"items"`
}

func init() {
	SchemeBuilder.Register(&SecurityProfile{}, &SecurityProfileList{}, &GlobalSecurityProfile{}, &GlobalSecurityProfileList{})
}
