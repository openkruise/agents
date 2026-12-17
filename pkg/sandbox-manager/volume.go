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
	"k8s.io/klog/v2"

	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

// VolumeInfo describes a PVC-created volume: Name is the PVC name and
// VolumeID is the bound PV name.
type VolumeInfo struct {
	Name     string
	VolumeID string
	Owner    string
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
	return &VolumeInfo{Name: info.Name, VolumeID: info.VolumeID, Owner: info.Owner}, nil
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
		volumes = append(volumes, VolumeInfo{Name: info.Name, VolumeID: info.VolumeID, Owner: info.Owner})
	}
	return volumes, nil
}

func (m *SandboxManager) GetVolume(ctx context.Context, namespace, volumeID, userID string) (*VolumeInfo, error) {
	info, err := m.infra.GetVolume(ctx, infra.GetVolumeOptions{
		Namespace: namespace,
		VolumeID:  volumeID,
		UserID:    userID,
	})
	if info == nil {
		return nil, err
	}
	return &VolumeInfo{Name: info.Name, VolumeID: info.VolumeID, Owner: info.Owner}, err
}

func (m *SandboxManager) ValidateVolumeMountOwners(ctx context.Context, volumeIDs []string, userID string) error {
	for _, volumeID := range volumeIDs {
		if _, err := m.GetVolume(ctx, "", volumeID, userID); err != nil {
			if managererrors.GetErrCode(err) == managererrors.ErrorNotFound {
				return managererrors.NewError(managererrors.ErrorBadRequest, "volume %q not found", volumeID)
			}
			klog.FromContext(ctx).Error(err, "Failed to validate CSI volume ownership", "volumeID", volumeID)
			return managererrors.WrapError(managererrors.ErrorInternal, err, "Failed to validate CSI volume ownership")
		}
	}
	return nil
}

// DeleteVolume deletes a volume through Infra.
func (m *SandboxManager) DeleteVolume(ctx context.Context, namespace, volumeID, userID string) error {
	return m.infra.DeleteVolume(ctx, infra.DeleteVolumeOptions{
		Namespace: namespace,
		VolumeID:  volumeID,
		UserID:    userID,
	})
}
