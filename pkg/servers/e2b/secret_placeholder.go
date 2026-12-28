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

package e2b

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/openkruise/agents/pkg/servers/e2b/models"
)

// Placeholder namespaces recognised inside header values. Only the two E2B
// placeholder starts are interpreted; any other ${...} text is opaque.
const (
	// placeholderNamespacePrefix is the widest E2B namespace. Fields other than
	// header values reject it so a reference wrapped in other template text is
	// caught there as well.
	placeholderNamespacePrefix = "${e2b."
	// secretPlaceholderStart and identityPlaceholderStart open the placeholders
	// E2B parses.
	secretPlaceholderStart   = "${e2b.secrets." // #nosec G101 -- placeholder start, not a credential
	identityPlaceholderStart = "${e2b.identity.tokens."
	// randomizedPlaceholderNamespace is the part of a name that selects the
	// randomized form; the name after it is the random part.
	randomizedPlaceholderNamespace = "v2."
	// maxSecretReferencesPerDomain counts distinct references before transforms
	// are merged, matching E2B.
	maxSecretReferencesPerDomain = 32
)

// randomPlaceholderPartPattern is 32 random bytes as unpadded base64url.
var randomPlaceholderPartPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// Format errors carry fixed reasons only: a malformed placeholder may still be
// a valid credential, so the input is never echoed.
var (
	errUnclosedPlaceholder           = errors.New("unclosed placeholder")
	errNestedPlaceholder             = errors.New("nested placeholder")
	errMalformedSecretPlaceholder    = errors.New("malformed secret placeholder: expected ${e2b.secrets.<name>}")
	errMalformedRandomized           = errors.New("malformed randomized placeholder")
	errIdentityTokenPlaceholder      = errors.New("identity token placeholders are not supported")
	errPlaceholderOutsideHeaderValue = errors.New("placeholders are only allowed in header values")
	errRepeatedRandomizedHeader      = errors.New("a randomized placeholder is set under a header name that already carries one (header names are case-insensitive)")
)

// nextSecretPlaceholder returns the offset of the first E2B placeholder in
// value and whether it is an identity token placeholder, or -1. Like E2B, it
// looks for the two known starts only: other ${...} text is opaque, so a
// reference wrapped in it is still a reference.
func nextSecretPlaceholder(value string) (int, bool) {
	secret := strings.Index(value, secretPlaceholderStart)
	identity := strings.Index(value, identityPlaceholderStart)
	switch {
	case secret < 0 && identity < 0:
		return -1, false
	case secret < 0 || (identity >= 0 && identity < secret):
		return identity, true
	default:
		return secret, false
	}
}

// scanSecretPlaceholders validates every E2B placeholder in a header value the
// way E2B parses it and returns the secret references it carries and whether
// any is randomized. A placeholder is nested when its name contains another
// E2B placeholder; text before or around it does not count.
func scanSecretPlaceholders(value string) (refs []string, randomized bool, err error) {
	for cursor := 0; cursor < len(value); {
		relative, identity := nextSecretPlaceholder(value[cursor:])
		if relative < 0 {
			return refs, randomized, nil
		}
		start := cursor + relative
		prefix := secretPlaceholderStart
		if identity {
			prefix = identityPlaceholderStart
		}
		nameStart := start + len(prefix)
		relativeEnd := strings.IndexByte(value[nameStart:], '}')
		if relativeEnd < 0 {
			return nil, false, errUnclosedPlaceholder
		}
		nameEnd := nameStart + relativeEnd
		if nested, _ := nextSecretPlaceholder(value[nameStart:nameEnd]); nested >= 0 {
			return nil, false, errNestedPlaceholder
		}
		name := value[nameStart:nameEnd]
		cursor = nameEnd + 1
		if identity {
			return nil, false, errIdentityTokenPlaceholder
		}
		if strings.HasPrefix(name, randomizedPlaceholderNamespace) {
			if !randomPlaceholderPartPattern.MatchString(strings.TrimPrefix(name, randomizedPlaceholderNamespace)) {
				return nil, false, errMalformedRandomized
			}
			randomized = true
		} else if _, err := models.CanonicalSecretName(name); err != nil {
			return nil, false, errMalformedSecretPlaceholder
		}
		// The reference keeps its namespace so the two forms never collide.
		refs = append(refs, value[start+len("${"):nameEnd])
	}
	return refs, randomized, nil
}

// invalidRequestBodyMessage replaces an error text that quotes a placeholder.
const invalidRequestBodyMessage = "Invalid request body: expected a JSON object matching the %s schema"

// decodeErrorMessage keeps the decoder's reason unless its text carries a
// placeholder, for example an unknown-field name; the Infra layer applies the
// same rule to inline security rules (redactDecodeError).
func decodeErrorMessage(err error, schema string) string {
	if strings.Contains(err.Error(), placeholderNamespacePrefix) {
		return fmt.Sprintf(invalidRequestBodyMessage, schema)
	}
	return err.Error()
}

// extensionErrorMessage keeps the extension parser's reason unless its text
// carries a placeholder: the parsers quote the submitted metadata value.
func extensionErrorMessage(err error) string {
	if strings.Contains(err.Error(), placeholderNamespacePrefix) {
		return "Bad extension param: invalid extension value"
	}
	return fmt.Sprintf("Bad extension param: %s", err.Error())
}

// rejectPlaceholdersOutsideHeaderValue fails when a field that is not a header
// value carries placeholder text. field names the position by path or index.
func rejectPlaceholdersOutsideHeaderValue(field string, values ...string) error {
	for _, value := range values {
		if strings.Contains(value, placeholderNamespacePrefix) {
			return fmt.Errorf("%s: %w", field, errPlaceholderOutsideHeaderValue)
		}
	}
	return nil
}

// rejectPlaceholdersInDestinations checks the L4 destination lists. It runs
// before destination validation, whose errors echo the entry.
func rejectPlaceholdersInDestinations(allowOut, denyOut []string) error {
	for i, entry := range allowOut {
		if err := rejectPlaceholdersOutsideHeaderValue(fmt.Sprintf("network.allowOut[%d]", i), entry); err != nil {
			return err
		}
	}
	for i, entry := range denyOut {
		if err := rejectPlaceholdersOutsideHeaderValue(fmt.Sprintf("network.denyOut[%d]", i), entry); err != nil {
			return err
		}
	}
	return nil
}

// validateSecretPlaceholders checks the raw network.rules of a create or update
// request before transforms are merged, and reports whether any header value
// references a secret. Every submitted value takes part, including values a
// later transform overrides. Domains are visited in sorted order so the
// reported index does not depend on map iteration.
func validateSecretPlaceholders(rules map[string][]models.SandboxNetworkRule) (bool, error) {
	if len(rules) == 0 {
		return false, nil
	}
	domains := make([]string, 0, len(rules))
	for domain := range rules {
		domains = append(domains, domain)
	}
	sort.Strings(domains)

	found := false
	for di, domain := range domains {
		if err := rejectPlaceholdersOutsideHeaderValue(fmt.Sprintf("network.rules[%d]", di), domain); err != nil {
			return false, err
		}
		refs := map[string]struct{}{}
		randomizedHeaders := map[string]struct{}{}
		for ri, rule := range rules[domain] {
			if rule.Transform == nil {
				continue
			}
			headers := rule.Transform.Headers
			names := make([]string, 0, len(headers))
			for name := range headers {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				value := headers[name]
				if err := rejectPlaceholdersOutsideHeaderValue(fmt.Sprintf("network.rules[%d][%d].transform.headers", di, ri), name); err != nil {
					return false, err
				}
				values, randomized, err := scanSecretPlaceholders(value)
				if err != nil {
					return false, fmt.Errorf("network.rules[%d][%d].transform.headers: %w", di, ri, err)
				}
				if len(values) == 0 {
					continue
				}
				found = true
				for _, ref := range values {
					refs[ref] = struct{}{}
				}
				if randomized {
					lower := strings.ToLower(name)
					if _, dup := randomizedHeaders[lower]; dup {
						return false, fmt.Errorf("network.rules[%d][%d].transform.headers: %w", di, ri, errRepeatedRandomizedHeader)
					}
					randomizedHeaders[lower] = struct{}{}
				}
			}
		}
		if len(refs) > maxSecretReferencesPerDomain {
			return false, fmt.Errorf("network.rules[%d]: %d distinct secret references exceed the maximum of %d", di, len(refs), maxSecretReferencesPerDomain)
		}
	}
	return found, nil
}
