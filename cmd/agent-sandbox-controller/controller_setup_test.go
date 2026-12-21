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
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

func TestControllerSetupHooks(t *testing.T) {
	original := controllerSetupHooks
	t.Cleanup(func() { controllerSetupHooks = original })
	controllerSetupHooks = nil

	registerControllerSetupHook(nil)
	require.Empty(t, controllerSetupHooks, "nil hooks must be ignored")

	var called []string
	registerControllerSetupHook(func(manager.Manager) error {
		called = append(called, "first")
		return nil
	})
	registerControllerSetupHook(func(manager.Manager) error {
		called = append(called, "second")
		return nil
	})
	require.Len(t, controllerSetupHooks, 2)

	require.NoError(t, executeControllerSetupHooks(nil))
	assert.Equal(t, []string{"first", "second"}, called)

	boom := errors.New("boom")
	registerControllerSetupHook(func(manager.Manager) error { return boom })
	called = nil
	err := executeControllerSetupHooks(nil)
	require.ErrorIs(t, err, boom)
	assert.Equal(t, []string{"first", "second"}, called, "execution must stop at the first failing hook")
	assert.Contains(t, err.Error(), "controller setup hook #2 failed")
}
