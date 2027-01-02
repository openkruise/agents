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

package infra

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/openkruise/agents/pkg/lifecycle"
	"github.com/openkruise/agents/pkg/sandboxresource"
)

func TestQuotaSandboxSnapshotEqual(t *testing.T) {
	snapshot := QuotaSandboxSnapshot{
		Owner:        "owner",
		AllocationID: "allocation",
		Resources:    []sandboxresource.ResourceUnit{{Name: "main"}},
		Live:         true,
		Running:      true,
	}
	require.True(t, snapshot.Equal(snapshot))
	for field := range reflect.TypeFor[QuotaSandboxSnapshot]().Fields() {
		t.Run(field.Name, func(t *testing.T) {
			changed := snapshot
			value := reflect.ValueOf(&changed).Elem().FieldByIndex(field.Index)
			require.False(t, value.IsZero(), "populate the fixture to test this field")
			value.SetZero()
			require.False(t, snapshot.Equal(changed))
		})
	}
}

func TestCreateSandboxOptionsJSON(t *testing.T) {
	opts := CreateSandboxOptions{
		Source:      "app",
		GenerateID:  func() (string, error) { return "id", nil },
		Admission:   &sandboxresource.SandboxAdmission{},
		AccessToken: "secret-token",
		Metadata:    map[string]string{"key": "secret-metadata"},
		InitRuntime: &InitRuntimeOptions{EnvVars: map[string]string{"key": "secret-env"}},
		Mounts:      []MountConfig{{Attributes: map[string]string{"key": "secret-mount"}}},
	}
	data, err := json.Marshal(opts)
	require.NoError(t, err)
	require.Contains(t, string(data), "app")
	require.NotContains(t, string(data), "secret-")
}

func TestReserveFailedSandboxFor_JSON(t *testing.T) {
	for _, tt := range []struct {
		name    string
		options any
		want    string
	}{
		{name: "claim unset", options: OpenKruiseCreateOptions{}, want: "null"},
		{
			name:    "claim forever",
			options: OpenKruiseCreateOptions{ReserveFailedSandboxFor: ptr.To(lifecycle.ReserveFailedSandboxForever)},
			want:    "-1",
		},
		{
			name:    "claim duration in nanoseconds",
			options: OpenKruiseCreateOptions{ReserveFailedSandboxFor: ptr.To(90 * time.Second)},
			want:    "90000000000",
		},
		{
			name:    "clone never",
			options: OpenKruiseCreateOptions{ReserveFailedSandboxFor: ptr.To(lifecycle.ReserveFailedSandboxNever)},
			want:    "0",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(tt.options)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &fields))
			require.Equal(t, tt.want, string(fields["reserveFailedSandboxFor"]))
		})
	}
}
