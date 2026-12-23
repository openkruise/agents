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

// Package identityapi defines the HTTPS JSON token service contract.
package identityapi

import (
	"fmt"
	"log/slog"
	"time"
)

const (
	AgentTokenPath             = "/"
	ActionHeader               = "X-Api-Action-Name"
	GetIdentityTokenAction     = "GetIdentityToken"
	RefreshTokenAction         = "RefreshToken"
	AgentTokenType             = "Agent"
	ExchangePrincipalTokenPath = "/oauth2/exchange-principal-token"
	GetResourceOAuth2TokenPath = "/oauth2/get-resource-oauth2-token"
	AgentTokenFile             = "/var/opt/sandbox/agent-token"
)

// Sensitive is serialized on the wire but never formatted as its value.
type Sensitive string

func (Sensitive) String() string             { return "[REDACTED]" }
func (Sensitive) GoString() string           { return "[REDACTED]" }
func (Sensitive) Format(w fmt.State, _ rune) { _, _ = fmt.Fprint(w, "[REDACTED]") }
func (Sensitive) LogValue() slog.Value       { return slog.StringValue("[REDACTED]") }

// ErrorResponse carries a non-sensitive failure and its audit correlation ID.
type ErrorResponse struct {
	Error     string `json:"error"`
	Reason    string `json:"reason"`
	RequestID string `json:"request_id"`
}

type IssueAgentTokenRequest struct {
	TokenType string           `json:"tokenType"`
	Agent     AgentReference   `json:"agent"`
	Sandbox   SandboxReference `json:"sandbox"`
}

type AgentReference struct {
	Namespace string `json:"namespace"`
	AgentName string `json:"agentName"`
}

type SandboxReference struct {
	PodNamespace string `json:"podNamespace"`
	PodName      string `json:"podName"`
	SandboxID    string `json:"sandboxId"`
	SandboxName  string `json:"sandboxName"`
	SandboxUID   string `json:"sandboxUid"`
}

type RefreshAgentTokenRequest struct {
	AccessToken  Sensitive `json:"accessToken"`
	RefreshToken Sensitive `json:"refreshToken"`
}

type IssueAgentTokenResponse struct {
	RequestID              string    `json:"requestId"`
	AccessToken            Sensitive `json:"accessToken"`
	AccessTokenExpiration  time.Time `json:"accessTokenExpiration"`
	RefreshToken           Sensitive `json:"refreshToken"`
	RefreshTokenExpiration time.Time `json:"refreshTokenExpiration"`
	SandboxClientID        string    `json:"sandboxClientId"`
}

type AgentTokenErrorResponse struct {
	RequestID string `json:"requestId"`
	Code      string `json:"code"`
	Message   string `json:"message"`
	Reason    string `json:"reason,omitempty"`
}

type ExchangePrincipalTokenRequest struct {
	IDToken Sensitive `json:"id_token"`
}

type ExchangePrincipalTokenResponse struct {
	PrincipalToken Sensitive `json:"principal_token"`
	ExpiresAt      time.Time `json:"expires_at"`
	RequestID      string    `json:"request_id"`
}

type GetResourceOAuth2TokenRequest struct {
	CredentialProviderName string   `json:"credential_provider_name"`
	RequestedScopes        []string `json:"requested_scopes,omitempty"`
}

type GetResourceOAuth2TokenResponse struct {
	Ready                 *OAuth2TokenReady            `json:"ready,omitempty"`
	AuthorizationRequired *OAuth2AuthorizationRequired `json:"authorization_required,omitempty"`
	RequestID             string                       `json:"request_id"`
}

type OAuth2TokenReady struct {
	AccessToken   Sensitive  `json:"access_token"`
	TokenType     string     `json:"token_type"`
	ExpiresAt     *time.Time `json:"expires_at"`
	GrantedScopes []string   `json:"granted_scopes"`
}

type OAuth2AuthorizationRequired struct {
	AuthorizationURL Sensitive `json:"authorization_url"`
	ExpiresAt        time.Time `json:"expires_at"`
}
