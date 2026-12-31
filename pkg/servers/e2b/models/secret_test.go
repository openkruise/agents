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
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCanonicalSecretName(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		want        string
		wantErrText string
	}{
		{name: "letters digits underscore dash", input: "GitHub_Token-1", want: "github_token-1"},
		{name: "lower-case is unchanged", input: "db-password", want: "db-password"},
		{name: "empty", input: "", wantErrText: "name must contain 1 to 128 characters"},
		{name: "over the length limit", input: strings.Repeat("a", maxSecretNameLength+1), wantErrText: "name must contain 1 to 128 characters"},
		{name: "space", input: "db password", wantErrText: "name may only contain letters, digits, '_' and '-'"},
		{name: "dot", input: "db.password", wantErrText: "name may only contain letters, digits, '_' and '-'"},
		{name: "reserved prefix", input: "SEC_db", wantErrText: `name must not start with the reserved prefix "sec_"`},
		{name: "reserved prefix inside is allowed", input: "my-sec_db", want: "my-sec_db"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CanonicalSecretName(tt.input)
			if tt.wantErrText != "" {
				require.Error(t, err)
				assert.Equal(t, tt.wantErrText, err.Error())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestValidateSecretValue(t *testing.T) {
	require.ErrorContains(t, ValidateSecretValue(""), "value is required")
	require.NoError(t, ValidateSecretValue(strings.Repeat("v", maxSecretValueBytes)))
	require.ErrorContains(t, ValidateSecretValue(strings.Repeat("v", maxSecretValueBytes+1)), "value exceeds the maximum of 16384 bytes")
	// Multibyte characters count as bytes.
	require.ErrorContains(t, ValidateSecretValue(strings.Repeat("中", maxSecretValueBytes/3+1)), "value exceeds the maximum")
}

func TestValidateSecretMetadata(t *testing.T) {
	metadata := func(n int) map[string]string {
		m := make(map[string]string, n)
		for i := 0; i < n; i++ {
			m[fmt.Sprintf("key-%d", i)] = "v"
		}
		return m
	}

	assert.NoError(t, ValidateSecretMetadata(nil))
	assert.NoError(t, ValidateSecretMetadata(map[string]string{}))
	assert.NoError(t, ValidateSecretMetadata(metadata(maxSecretMetadataItems)))
	assert.EqualError(t, ValidateSecretMetadata(metadata(maxSecretMetadataItems+1)), "metadata exceeds the maximum of 32 entries")
	assert.EqualError(t, ValidateSecretMetadata(map[string]string{strings.Repeat("k", maxSecretMetadataKeyB+1): "v"}), "metadata key exceeds the maximum of 128 bytes")
	assert.EqualError(t, ValidateSecretMetadata(map[string]string{"k": strings.Repeat("v", maxSecretMetadataValueB+1)}), "metadata value exceeds the maximum of 1024 bytes")

	// Nine 1024-byte values are within the per-entry limits but exceed the total.
	total := map[string]string{}
	for i := 0; i < 9; i++ {
		total["key-"+strings.Repeat("0", i)] = strings.Repeat("v", maxSecretMetadataValueB)
	}
	assert.EqualError(t, ValidateSecretMetadata(total), "metadata exceeds the maximum of 8192 bytes in total")
}

func TestSecretPlaceholderFor(t *testing.T) {
	assert.Equal(t, "${e2b.secrets.db}", SecretPlaceholderFor("db", ""))
	assert.Equal(t, "${e2b.secrets.v2.random}", SecretPlaceholderFor("db", "${e2b.secrets.v2.random}"))
}

func TestNewRandomizedPlaceholder(t *testing.T) {
	first, err := NewRandomizedPlaceholder()
	require.NoError(t, err)
	second, err := NewRandomizedPlaceholder()
	require.NoError(t, err)

	pattern := regexp.MustCompile(`^\$\{e2b\.secrets\.v2\.[A-Za-z0-9_-]{43}\}$`)
	assert.Regexp(t, pattern, first)
	assert.Regexp(t, pattern, second)
	assert.NotEqual(t, first, second)
	assert.Equal(t, first, SecretPlaceholderFor("any-name", first))
}
