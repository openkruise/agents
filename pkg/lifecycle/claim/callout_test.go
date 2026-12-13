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

package claim

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/externalgate"
)

// TestWaitExternalCallout covers the claim-time gate primitive: only stamped
// sandboxes are gated, an unknown adapter or nil registry fails fast, and the
// adapter's response decides. The external service is a plain HTTP test
// server; mTLS transport behavior is covered in pkg/externalgate tests.
func TestWaitExternalCallout(t *testing.T) {
	newBox := func(adapterName string, extraAnnotations ...map[string]string) *v1alpha1.Sandbox {
		annotations := map[string]string{}
		if adapterName != "" {
			annotations[v1alpha1.AnnotationExternalCallout] = adapterName
		}
		for _, extra := range extraAnnotations {
			for k, v := range extra {
				annotations[k] = v
			}
		}
		return &v1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "sbx-1",
				Namespace:   "default",
				UID:         types.UID("uid-1"),
				Annotations: annotations,
			},
		}
	}

	tests := []struct {
		name        string
		box         *v1alpha1.Sandbox
		approved    bool
		status      int
		nilRegistry bool
		expectError string
		expectCalls int32
		wantParams  map[string]string
	}{
		{
			name:     "no annotation - gate skipped",
			box:      newBox(""),
			approved: true,
		},
		{
			name:        "approved - request carries sandbox identity",
			box:         newBox("test-adapter"),
			approved:    true,
			expectCalls: 1,
		},
		{
			name: "tenant network parameters forwarded to the adapter",
			box: newBox("test-adapter", map[string]string{
				v1alpha1.NetworkAnnotationPrefix + "external-security-group-id": "sg-abc123",
			}),
			approved:    true,
			expectCalls: 1,
			wantParams:  map[string]string{"external-security-group-id": "sg-abc123"},
		},
		{
			name:        "declined",
			box:         newBox("test-adapter"),
			approved:    false,
			expectError: "callout did not approve",
			expectCalls: 1,
		},
		{
			name:        "unknown adapter fails fast",
			box:         newBox("ghost"),
			approved:    true,
			expectError: "not registered",
			expectCalls: 0,
		},
		{
			name:        "nil registry fails fast",
			box:         newBox("test-adapter"),
			approved:    true,
			nilRegistry: true,
			expectError: "no callout registry is configured",
			expectCalls: 0,
		},
		{
			name:        "server failure surfaces the transport error",
			box:         newBox("test-adapter"),
			status:      http.StatusInternalServerError,
			expectError: "transient failure",
			expectCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			var bodies []externalgate.Request
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var body externalgate.Request
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				bodies = append(bodies, body)
				if tt.status != 0 {
					w.WriteHeader(tt.status)
					return
				}
				w.Write([]byte(`{"code":0,"message":"success","approved":`))
				if tt.approved {
					w.Write([]byte(`true}`))
				} else {
					w.Write([]byte(`false}`))
				}
			}))
			defer srv.Close()

			var reg *externalgate.Registry
			if !tt.nilRegistry {
				var err error
				reg, err = externalgate.NewRegistry([]externalgate.Adapter{{
					Name:     "test-adapter",
					Endpoint: srv.URL + "/api/v1/notify",
					Timeout:  5 * time.Second,
				}}, externalgate.DefaultMaxInflight, externalgate.DefaultTimeout)
				require.NoError(t, err)
			}

			err := waitExternalCallout(t.Context(), tt.box, reg)
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.expectCalls, calls.Load())
			for _, body := range bodies {
				assert.Equal(t, "sbx-1", body.Name)
				assert.Equal(t, "uid-1", body.ID)
				assert.Equal(t, "default", body.Namespace)
				assert.NotEmpty(t, body.RequestID)
			}
			if tt.wantParams != nil {
				require.Len(t, bodies, 1)
				assert.Equal(t, tt.wantParams, bodies[0].Parameters)
			}
		})
	}
}
