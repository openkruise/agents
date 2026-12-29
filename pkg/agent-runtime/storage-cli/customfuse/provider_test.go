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

	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/openkruise/agents/pkg/agent-runtime/storage-cli/storage"
)

func TestProviderOpaqueAttributes(t *testing.T) {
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

func TestProviderMountCancellation(t *testing.T) {
	p, ok := storage.Lookup(driverName)
	require.True(t, ok)
	require.Equal(t, "customfuse", p.SubDir())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := &csi.NodePublishVolumeRequest{VolumeId: "volume", TargetPath: "/data"}
	require.Equal(t, codes.Canceled, status.Code(p.Mount(ctx, req)))
	require.NoError(t, p.Unmount(t.Context(), req))
}
