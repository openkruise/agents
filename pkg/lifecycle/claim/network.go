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

package claim

import (
	"fmt"
	"regexp"
	"strings"
)

// NetworkPolicy describes outbound access and request header assignments by domain.
type NetworkPolicy struct {
	AllowOut            []string
	DenyOut             []string
	AllowInternetAccess *bool
	// On update, nil preserves assignments and an empty map clears them.
	HeaderRules map[string]map[string]string
}

// OpenKruiseNetworkOptions carries validated, backend-specific delivery options.
type OpenKruiseNetworkOptions struct {
	SecurityRules   string
	SecurityProfile string
}

const maxHeaderValueLength = 2048

var headerNameSyntaxPattern = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+\-.^_|~]+$`)

// ValidHeaderName reports whether a name is accepted in an outbound HTTP header rule.
func ValidHeaderName(name string) bool { return headerNameSyntaxPattern.MatchString(name) }

// ValidateHeaderAssignment checks a header that will be injected into outbound requests.
func ValidateHeaderAssignment(name, value string) error {
	if !ValidHeaderName(name) {
		return fmt.Errorf("header name %q is invalid", name)
	}
	if strings.EqualFold(name, "host") {
		return fmt.Errorf("Host cannot be modified")
	}
	if len(value) > maxHeaderValueLength {
		return fmt.Errorf("header %q value exceeds %d characters", name, maxHeaderValueLength)
	}
	// The value is stored and injected verbatim; a control character (most
	// importantly CR/LF) would let a tenant smuggle additional headers into
	// the mutated request.
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] == 0x7f {
			return fmt.Errorf("header %q value contains a control character at position %d", name, i)
		}
	}
	return nil
}
