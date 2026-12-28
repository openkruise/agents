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
	"errors"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/openkruise/agents/pkg/agent-runtime/storage-cli/storage"
)

func TestProviderValidateWithoutIdentityResolver(t *testing.T) {
	original := resolveIdentity
	resolveIdentity = nil
	t.Cleanup(func() { resolveIdentity = original })
	p, ok := storage.Lookup(driverName)
	require.True(t, ok)
	for _, tc := range []struct {
		name       string
		attributes map[string]string
	}{
		{name: "no object storage parameters"},
		{name: "opaque client parameters", attributes: map[string]string{"client-option": "value"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &csi.NodePublishVolumeRequest{VolumeId: "volume", TargetPath: "/data", VolumeContext: tc.attributes}
			before := proto.Clone(req)
			require.NoError(t, p.Validate(req))
			assert.True(t, proto.Equal(before, req), "validation must preserve the request")
		})
	}
}

func TestProviderIdentityAndMountCancellation(t *testing.T) {
	original := resolveIdentity
	t.Cleanup(func() { resolveIdentity = original })
	sentinel := errors.New("identity unavailable")
	for _, tc := range []struct {
		name         string
		resolver     bool
		identity     string
		identityErr  error
		wantIdentity string
	}{
		{name: "no resolver", wantIdentity: "caller"},
		{name: "resolver declines", resolver: true, wantIdentity: "caller"},
		{name: "trusted identity replaces caller", resolver: true, identity: "resolved", wantIdentity: "resolved"},
		{name: "identity failure stops publish", resolver: true, identityErr: sentinel, wantIdentity: "caller"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolveIdentity = nil
			calls := 0
			if tc.resolver {
				resolveIdentity = func(req *csi.NodePublishVolumeRequest) (string, error) {
					calls++
					require.Equal(t, "value", req.VolumeContext["client-option"])
					return tc.identity, tc.identityErr
				}
			}
			p := &provider{}
			assert.Equal(t, "customfuse", p.SubDir())
			req := &csi.NodePublishVolumeRequest{VolumeId: "volume", TargetPath: "/data", VolumeContext: map[string]string{"sandboxId": "caller", "client-option": "value"}}
			before := proto.Clone(req)
			err := p.Validate(req)
			if tc.identityErr != nil {
				require.ErrorIs(t, err, sentinel)
			} else {
				require.NoError(t, err)
			}
			assert.True(t, proto.Equal(before, req), "validation must not inject identity")
			// Exercise the real CSI client with an already cancelled context. No host
			// socket or mount is needed, and cancellation must reach the caller.
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			err = p.Mount(ctx, req)
			if tc.identityErr != nil {
				require.ErrorIs(t, err, sentinel)
			} else {
				require.ErrorContains(t, err, "NodePublishVolume failed")
				require.Equal(t, codes.Canceled, status.Code(err))
			}
			assert.Equal(t, tc.wantIdentity, req.VolumeContext["sandboxId"])
			assert.Equal(t, "value", req.VolumeContext["client-option"])
			if tc.resolver {
				assert.Equal(t, 2, calls)
			}
			// Unmount is deliberately a no-op and must not resolve identity again.
			require.NoError(t, p.Unmount(ctx, req))
			if tc.resolver {
				assert.Equal(t, 2, calls)
			}
		})
	}
}
