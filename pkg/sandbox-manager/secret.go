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

package sandbox_manager

import (
	"context"

	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

// SecretInfo describes one team-owned secret. The value is never part of it.
type SecretInfo = infra.SecretInfo

// CreateSecretOptions carries a secret create request in manager-owned terms.
// Name is the canonical lower-case name. RandomizedPlaceholder is stored
// verbatim; empty disables random placeholders.
type CreateSecretOptions struct {
	Team                  string
	Name                  string
	Value                 string
	Metadata              map[string]string
	RandomizedPlaceholder string
}

// UpdateSecretOptions changes the value and/or metadata of a team's secret,
// addressed by public ID or canonical name. A nil Value keeps the current
// value; nil Metadata keeps it and an empty map clears it.
type UpdateSecretOptions struct {
	Team     string
	SecretID string
	Value    *string
	Metadata map[string]string
}

// CreateSecret stores one secret in the configured secrets namespace and
// enforces the per-team count limit.
func (m *SandboxManager) CreateSecret(ctx context.Context, opts CreateSecretOptions) (*SecretInfo, error) {
	return m.infra.CreateSecret(ctx, infra.CreateSecretOptions{
		Namespace:             m.secretsNamespace,
		Team:                  opts.Team,
		Name:                  opts.Name,
		Value:                 opts.Value,
		Metadata:              opts.Metadata,
		RandomizedPlaceholder: opts.RandomizedPlaceholder,
		MaxSecrets:            m.maxSecrets,
	})
}

// ListSecrets returns the team's secrets.
func (m *SandboxManager) ListSecrets(ctx context.Context, team string) ([]*SecretInfo, error) {
	return m.infra.ListSecrets(ctx, infra.ListSecretsOptions{Namespace: m.secretsNamespace, Team: team})
}

// GetSecret resolves the team's secret by public ID or canonical name. A secret
// of another team is reported as not found so its existence is not disclosed.
func (m *SandboxManager) GetSecret(ctx context.Context, team, secretID string) (*SecretInfo, error) {
	return m.infra.GetSecret(ctx, infra.GetSecretOptions{Namespace: m.secretsNamespace, Team: team, SecretID: secretID})
}

// UpdateSecret updates the team's secret through Infra.
func (m *SandboxManager) UpdateSecret(ctx context.Context, opts UpdateSecretOptions) (*SecretInfo, error) {
	return m.infra.UpdateSecret(ctx, infra.UpdateSecretOptions{
		Namespace: m.secretsNamespace,
		Team:      opts.Team,
		SecretID:  opts.SecretID,
		Value:     opts.Value,
		Metadata:  opts.Metadata,
	})
}

// DeleteSecret deletes the team's secret through Infra.
func (m *SandboxManager) DeleteSecret(ctx context.Context, team, secretID string) error {
	return m.infra.DeleteSecret(ctx, infra.DeleteSecretOptions{Namespace: m.secretsNamespace, Team: team, SecretID: secretID})
}
