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

// Volume operations only expose detached values to callers.
type (
	VolumeInfo                    = infra.VolumeInfo
	CreateVolumeOptions           = infra.CreateVolumeOptions
	OpenKruiseCreateVolumeOptions = infra.OpenKruiseCreateVolumeOptions
)

// CreateVolume creates a volume through Infra.
func (m *SandboxManager) CreateVolume(ctx context.Context, opts CreateVolumeOptions) (*VolumeInfo, error) {
	return m.infra.CreateVolume(ctx, opts)
}

// ListVolumes lists the team's volumes in a namespace through Infra.
func (m *SandboxManager) ListVolumes(ctx context.Context, namespace string) ([]VolumeInfo, error) {
	return m.infra.ListVolumes(ctx, infra.ListVolumesOptions{
		Namespace: namespace,
	})
}

// GetVolume resolves a PVC-backed volume within the caller's team namespace
// through Infra. A raw cluster PV or an inaccessible claim is ErrorNotFound.
func (m *SandboxManager) GetVolume(ctx context.Context, namespace, volumeID string) (*VolumeInfo, error) {
	return m.infra.GetVolume(ctx, infra.GetVolumeOptions{
		Namespace: namespace,
		VolumeID:  volumeID,
	})
}

// DeleteVolume deletes a volume through Infra.
func (m *SandboxManager) DeleteVolume(ctx context.Context, namespace, volumeID string) error {
	return m.infra.DeleteVolume(ctx, infra.DeleteVolumeOptions{
		Namespace: namespace,
		VolumeID:  volumeID,
	})
}
