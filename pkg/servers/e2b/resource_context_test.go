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

package e2b

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/openkruise/agents/pkg/servers/web"
)

func TestWithSandboxResourceContext(t *testing.T) {
	tests := []struct {
		name    string
		apiErr  *web.ApiError
		missing bool
		want    *web.ApiError
	}{
		{name: "nil error remains nil"},
		{name: "nil sandbox does not disclose context", missing: true,
			apiErr: &web.ApiError{Message: "failed"}, want: &web.ApiError{Message: "failed"}},
		{name: "authorized resource is appended", apiErr: &web.ApiError{Code: 500, Message: "failed"},
			want: &web.ApiError{Code: 500, Message: "failed; sandboxResource=team-a/sandbox-a"}},
		{name: "existing context is not duplicated", apiErr: &web.ApiError{Message: "failed; sandboxResource=team-a/sandbox-a"},
			want: &web.ApiError{Message: "failed; sandboxResource=team-a/sandbox-a"}},
		{name: "prefix-overlapping resource is still appended", apiErr: &web.ApiError{Message: "failed; sandboxResource=team-a/sandbox-a-2"},
			want: &web.ApiError{Message: "failed; sandboxResource=team-a/sandbox-a-2; sandboxResource=team-a/sandbox-a"}},
		{name: "empty message gets the resource", apiErr: &web.ApiError{},
			want: &web.ApiError{Message: "sandboxResource=team-a/sandbox-a"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.missing {
				assert.Equal(t, tt.want, withSandboxResourceContext(tt.apiErr, nil))
				return
			}
			assert.Equal(t, tt.want, appendSandboxResource(tt.apiErr, "team-a", "sandbox-a"))
		})
	}
}
