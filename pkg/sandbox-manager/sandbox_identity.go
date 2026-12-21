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

import "errors"

// identityGenerator returns the Manager-owned identity capability passed into
// a create call. The capability never receives a candidate object; the backend
// writes the returned ID in the same persistence that publishes the instance.
// When short IDs are disabled, nil tells the backend to use the immutable
// name-derived legacy ID instead.
func (m *SandboxManager) identityGenerator() func() (string, error) {
	if !m.enableShortID {
		return nil
	}
	return func() (string, error) {
		if m.generateSandboxID == nil {
			return "", errors.New("short sandbox ID generator is not initialized")
		}
		id, err := m.generateSandboxID()
		if err != nil {
			return "", err
		}
		return m.shortIDPrefix + id, nil
	}
}
