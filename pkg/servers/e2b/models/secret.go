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

package models

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"
)

// E2B Secrets are write-only values referenced from sandbox network header
// rules through placeholders. Only metadata is ever returned.
const (
	// SecretPlaceholderFormat resolves a secret by its canonical name.
	SecretPlaceholderFormat = "${e2b.secrets.%s}" // #nosec G101 -- placeholder format, not a credential
	// RandomizedPlaceholderFormat resolves a secret only through the random
	// part generated at creation. Treat the placeholder like a credential.
	RandomizedPlaceholderFormat = "${e2b.secrets.v2.%s}"
	// SecretIDPrefix introduces a public secret ID.
	SecretIDPrefix = "sec_"
	// IncludePlaceholderTrue and IncludePlaceholderFalse are the only values the
	// includePlaceholder query parameter accepts.
	IncludePlaceholderTrue  = "true"
	IncludePlaceholderFalse = "false"

	maxSecretNameLength     = 128
	maxSecretValueBytes     = 16 * 1024
	maxSecretMetadataItems  = 32
	maxSecretMetadataKeyB   = 128
	maxSecretMetadataValueB = 1024
	maxSecretMetadataBytes  = 8192
	// randomPlaceholderBytes is the entropy of the random placeholder part.
	randomPlaceholderBytes = 32
)

var secretNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// Secret is the metadata view of one secret. The value is never returned.
type Secret struct {
	SecretID       string            `json:"secretID"`
	Name           string            `json:"name"`
	CurrentVersion int64             `json:"currentVersion"`
	Metadata       map[string]string `json:"metadata"`
	CreatedAt      string            `json:"createdAt"`
	UpdatedAt      string            `json:"updatedAt"`
	// RandomizedPlaceholder reports, as E2B defines it, whether the secret
	// resolves only through a randomized reference. It is returned by every
	// endpoint, like the mode itself, whether or not Placeholder is.
	RandomizedPlaceholder bool `json:"randomizedPlaceholder"`
	// Placeholder is the reference to use in network header rules. It is omitted
	// when the caller excluded it or on update responses.
	Placeholder string `json:"placeholder,omitempty"`
}

// NewSecret creates a secret. Name is lower-cased before storage; Value is
// required. RandomizedPlaceholder opts into name-independent resolution.
type NewSecret struct {
	Name                  string            `json:"name"`
	Value                 string            `json:"value"`
	Metadata              map[string]string `json:"metadata,omitempty"`
	RandomizedPlaceholder *bool             `json:"randomizedPlaceholder,omitempty"`
}

// SecretUpdate replaces the value and/or metadata. An omitted field keeps its
// current value; an explicit empty metadata object clears it.
type SecretUpdate struct {
	Value    *string           `json:"value,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// CanonicalSecretName validates a secret name and returns its lower-case form.
func CanonicalSecretName(name string) (string, error) {
	if name == "" || len(name) > maxSecretNameLength {
		return "", fmt.Errorf("name must contain 1 to %d characters", maxSecretNameLength)
	}
	if !secretNamePattern.MatchString(name) {
		return "", fmt.Errorf("name may only contain letters, digits, '_' and '-'")
	}
	canonical := strings.ToLower(name)
	if strings.HasPrefix(canonical, SecretIDPrefix) {
		return "", fmt.Errorf("name must not start with the reserved prefix %q", SecretIDPrefix)
	}
	return canonical, nil
}

// ValidateSecretValue enforces the per-secret size limit.
func ValidateSecretValue(value string) error {
	if value == "" {
		return fmt.Errorf("value is required")
	}
	if len(value) > maxSecretValueBytes {
		return fmt.Errorf("value exceeds the maximum of %d bytes", maxSecretValueBytes)
	}
	return nil
}

// ValidateSecretMetadata enforces the item count and size limits.
func ValidateSecretMetadata(metadata map[string]string) error {
	if len(metadata) == 0 {
		return nil
	}
	if len(metadata) > maxSecretMetadataItems {
		return fmt.Errorf("metadata exceeds the maximum of %d entries", maxSecretMetadataItems)
	}
	total := 0
	for key, value := range metadata {
		if len(key) > maxSecretMetadataKeyB {
			return fmt.Errorf("metadata key exceeds the maximum of %d bytes", maxSecretMetadataKeyB)
		}
		if len(value) > maxSecretMetadataValueB {
			return fmt.Errorf("metadata value exceeds the maximum of %d bytes", maxSecretMetadataValueB)
		}
		total += len(key) + len(value)
	}
	if total > maxSecretMetadataBytes {
		return fmt.Errorf("metadata exceeds the maximum of %d bytes in total", maxSecretMetadataBytes)
	}
	return nil
}

// SecretPlaceholderFor returns the placeholder of a secret given its name and
// its stored randomized placeholder, which takes precedence when present.
func SecretPlaceholderFor(name, randomizedPlaceholder string) string {
	if randomizedPlaceholder != "" {
		return randomizedPlaceholder
	}
	return fmt.Sprintf(SecretPlaceholderFormat, name)
}

// NewRandomizedPlaceholder generates the server-side random placeholder. The
// random part is 32 bytes encoded as unpadded base64url, matching E2B.
func NewRandomizedPlaceholder() (string, error) {
	buf := make([]byte, randomPlaceholderBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate random placeholder: %w", err)
	}
	return fmt.Sprintf(RandomizedPlaceholderFormat, base64.RawURLEncoding.EncodeToString(buf)), nil
}
