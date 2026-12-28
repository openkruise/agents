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

package customfuse

import (
	"context"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/openkruise/agents/pkg/agent-runtime/storage-cli/storage"
)

// TODO: Provide a matching Custom FUSE CSI sidecar and deployment example.
const driverName = "customfuseplugin.csi.openkruise.io"

func init() { storage.Register(&provider{}) }

// resolveIdentity optionally supplies a trusted identity for authenticated mounts.
// Extensions may install the resolver; ordinary mounts need no identity hook.
var resolveIdentity func(*csi.NodePublishVolumeRequest) (string, error)

type provider struct{}

func (p *provider) Driver() string { return driverName }

func (p *provider) SubDir() string { return "customfuse" }

func (p *provider) Validate(req *csi.NodePublishVolumeRequest) error {
	if resolveIdentity == nil {
		return nil
	}
	_, err := resolveIdentity(req)
	return err
}

func (p *provider) Mount(ctx context.Context, req *csi.NodePublishVolumeRequest) error {
	if resolveIdentity != nil {
		sandboxID, err := resolveIdentity(req)
		if err != nil {
			return err
		}
		if sandboxID != "" {
			req.VolumeContext["sandboxId"] = sandboxID
		}
	}
	return storage.RunNodePublishVolume(ctx, driverName, req)
}

func (p *provider) Unmount(_ context.Context, _ *csi.NodePublishVolumeRequest) error { return nil }
