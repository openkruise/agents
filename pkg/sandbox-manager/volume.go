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
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

// VolumeInfo describes a PVC-created volume: Name is the PVC name and
// VolumeID is the bound PV name.
type VolumeInfo struct {
	Name     string
	VolumeID string
}

// CreateVolumeOptions carries a volume create request in manager-owned terms
// so API callers need no infra types.
type CreateVolumeOptions struct {
	Namespace        string
	Name             string
	UserID           string
	StorageSize      resource.Quantity
	StorageClass     string
	AccessMode       string
	WaitBoundTimeout time.Duration
}

// CreateVolume creates a volume through Infra.
func (m *SandboxManager) CreateVolume(ctx context.Context, opts CreateVolumeOptions) (*VolumeInfo, error) {
	info, err := m.infra.CreateVolume(ctx, infra.CreateVolumeOptions{
		Namespace:        opts.Namespace,
		Name:             opts.Name,
		UserID:           opts.UserID,
		StorageSize:      opts.StorageSize,
		StorageClass:     opts.StorageClass,
		AccessMode:       opts.AccessMode,
		WaitBoundTimeout: opts.WaitBoundTimeout,
	})
	if err != nil {
		return nil, err
	}
	return &VolumeInfo{Name: info.Name, VolumeID: info.VolumeID}, nil
}

// ListVolumes lists the caller's volumes through Infra.
func (m *SandboxManager) ListVolumes(ctx context.Context, namespace, userID string) ([]VolumeInfo, error) {
	infos, err := m.infra.ListVolumes(ctx, infra.ListVolumesOptions{
		Namespace: namespace,
		UserID:    userID,
	})
	if err != nil {
		return nil, err
	}
	volumes := make([]VolumeInfo, 0, len(infos))
	for _, info := range infos {
		volumes = append(volumes, VolumeInfo{Name: info.Name, VolumeID: info.VolumeID})
	}
	return volumes, nil
}

// GetVolume resolves a volume by its ID through Infra. userID is the caller:
// a foreign-owned volume yields a nil result with no error, and the denial is
// logged by Infra.
func (m *SandboxManager) GetVolume(ctx context.Context, namespace, volumeID, userID string) (*VolumeInfo, error) {
	info, err := m.infra.GetVolume(ctx, infra.GetVolumeOptions{
		Namespace: namespace,
		VolumeID:  volumeID,
		UserID:    userID,
	})
	if err != nil || info == nil {
		return nil, err
	}
	return &VolumeInfo{Name: info.Name, VolumeID: info.VolumeID}, nil
}

// DeleteVolume deletes a volume through Infra.
func (m *SandboxManager) DeleteVolume(ctx context.Context, namespace, volumeID, userID string) error {
	return m.infra.DeleteVolume(ctx, infra.DeleteVolumeOptions{
		Namespace: namespace,
		VolumeID:  volumeID,
		UserID:    userID,
	})
}
