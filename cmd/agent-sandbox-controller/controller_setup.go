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

package main

import (
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/manager"
)

// controllerSetupHooks holds extension callbacks invoked from main right
// after controller.SetupWithManager and before the manager starts. Unlike
// per-controller setup hooks, these run unconditionally and are not gated by
// feature flags or CRD discovery, so distribution extensions can capture the
// manager's cached client (or attach runnables) regardless of which optional
// controllers are enabled.
var controllerSetupHooks []func(manager.Manager) error

// registerControllerSetupHook appends h to the setup hook list. It MUST be
// called during init() only.
func registerControllerSetupHook(h func(manager.Manager) error) {
	if h == nil {
		return
	}
	controllerSetupHooks = append(controllerSetupHooks, h)
}

// executeControllerSetupHooks runs every registered hook in order and stops
// at the first failure.
func executeControllerSetupHooks(mgr manager.Manager) error {
	for i, h := range controllerSetupHooks {
		if err := h(mgr); err != nil {
			return fmt.Errorf("controller setup hook #%d failed: %w", i, err)
		}
	}
	return nil
}
