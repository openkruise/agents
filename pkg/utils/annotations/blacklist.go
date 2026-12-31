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

package annotations

import (
	"strings"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

// BlackListPrefix lists annotation key prefixes reserved for internal use.
// Keys with these prefixes are managed by the sandbox controller and
// sandbox-manager themselves, so user-supplied metadata must never carry
// them and they must never be propagated onto user-facing resources such
// as the pod template.
var BlackListPrefix = []string{
	agentsv1alpha1.E2BPrefix,
	agentsv1alpha1.SandboxPrefix,
	agentsv1alpha1.InternalPrefix,
}

// IsBlackListed checks user input and propagation to Pod templates.
// Public metadata projections omit only prefix-reserved keys; the two exact
// keys remain visible under the public metadata contract.
func IsBlackListed(key string) bool {
	switch key {
	case agentsv1alpha1.AnnotationTokenRefreshStatus, agentsv1alpha1.AnnotationStorageAuth:
		return true
	}
	return HasBlackListedPrefix(key)
}

// HasBlackListedPrefix identifies internal metadata excluded from public views.
func HasBlackListedPrefix(key string) bool {
	for _, prefix := range BlackListPrefix {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// FilterBlackListed returns the non-reserved annotations, or nil if none remain.
func FilterBlackListed(annotations map[string]string) map[string]string {
	if len(annotations) == 0 {
		return nil
	}
	var filtered map[string]string
	for k, v := range annotations {
		if IsBlackListed(k) {
			continue
		}
		if filtered == nil {
			filtered = make(map[string]string)
		}
		filtered[k] = v
	}
	return filtered
}
