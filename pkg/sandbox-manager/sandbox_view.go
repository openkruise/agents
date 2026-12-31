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
	"maps"
	"slices"

	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

// SandboxView is the detached observation authorized by this Manager. An API
// can pass it back for a specific operation without access to the backend handle.
type SandboxView struct {
	info        infra.SandboxInfo
	credentials infra.SandboxCredentials
	handle      infra.Sandbox
	manager     *SandboxManager
}

func (m *SandboxManager) newSandboxView(sandbox infra.Sandbox) *SandboxView {
	return &SandboxView{
		info:        sandbox.Describe(),
		credentials: sandbox.Credentials(),
		handle:      sandbox,
		manager:     m,
	}
}

// Info returns a copy of the observed business values.
func (v *SandboxView) Info() infra.SandboxInfo {
	info := v.info
	info.Resources = slices.Clone(info.Resources)
	info.Metadata = maps.Clone(info.Metadata)
	if info.OpenKruise != nil {
		openKruise := *info.OpenKruise
		info.OpenKruise = &openKruise
	}
	return info
}

func (v *SandboxView) Credentials() infra.SandboxCredentials { return v.credentials }

func (v *SandboxView) GetNamespace() string       { return v.info.Namespace }
func (v *SandboxView) GetName() string            { return v.info.Name }
func (v *SandboxView) GetSandboxID() string       { return v.info.ID }
func (v *SandboxView) GetState() (string, string) { return v.info.State, v.info.Reason }

func (m *SandboxManager) boundHandle(view *SandboxView) (infra.Sandbox, error) {
	if view == nil || view.handle == nil || view.manager != m {
		return nil, managererrors.NewError(managererrors.ErrorNotAllowed, "sandbox operation requires a view from this manager")
	}
	return view.handle, nil
}
