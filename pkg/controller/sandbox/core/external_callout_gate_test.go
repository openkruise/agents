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

package core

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
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/externalgate"
)

// TestInitializeExternalCalloutGate exercises the re-mount gate wiring in
// Initialize: only sandboxes carrying AnnotationExternalCallout and at least
// one CSI mount are gated, an unknown adapter or nil registry fails fast, a
// declined/failed callout stops initialization before any mount work, and an
// approval lets the flow continue untouched. The external service is a plain
// HTTP test server: mTLS transport behavior is covered in pkg/externalgate tests.
func TestInitializeExternalCalloutGate(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(sch))
	require.NoError(t, agentsv1alpha1.AddToScheme(sch))

	const mountAnnotation = `[{"pvName":"non-existent-pv","mountPath":"/data"}]`

	newBox := func(calloutAdapter string, withMounts bool, extraAnnotations ...map[string]string) *agentsv1alpha1.Sandbox {
		annotations := map[string]string{}
		if calloutAdapter != "" {
			annotations[agentsv1alpha1.AnnotationExternalCallout] = calloutAdapter
		}
		if withMounts {
			annotations[agentsv1alpha1.AnnotationCSIVolumeConfig] = mountAnnotation
		}
		for _, extra := range extraAnnotations {
			for k, v := range extra {
				annotations[k] = v
			}
		}
		return &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-sandbox-gate",
				Namespace:   "default",
				Labels:      map[string]string{agentsv1alpha1.LabelSandboxClaimName: "my-claim"},
				Annotations: annotations,
			},
		}
	}

	tests := []struct {
		name        string
		box         *agentsv1alpha1.Sandbox
		approved    bool
		status      int
		nilRegistry bool
		expectError string
		expectCalls int32
		wantParams  map[string]string
	}{
		{
			name:        "no callout annotation - gate skipped entirely",
			box:         newBox("", true),
			expectError: "failed to generate csi mount options config",
			expectCalls: 0,
		},
		{
			name:        "approved - initialization continues past the gate",
			box:         newBox("test-adapter", true),
			approved:    true,
			expectError: "failed to generate csi mount options config",
			expectCalls: 1,
		},
		{
			name: "tenant network parameters forwarded to the adapter",
			box: newBox("test-adapter", true, map[string]string{
				agentsv1alpha1.NetworkAnnotationPrefix + "external-security-group-id": "sg-abc123",
			}),
			approved:    true,
			expectError: "failed to generate csi mount options config",
			expectCalls: 1,
			wantParams:  map[string]string{"external-security-group-id": "sg-abc123"},
		},
		{
			name:        "declined - initialization stops before any mount work",
			box:         newBox("test-adapter", true),
			approved:    false,
			expectError: "callout did not approve",
			expectCalls: 1,
		},
		{
			name:        "unknown adapter fails fast",
			box:         newBox("ghost", true),
			approved:    true,
			expectError: "not registered",
			expectCalls: 0,
		},
		{
			name:        "nil registry fails fast",
			box:         newBox("test-adapter", true),
			approved:    true,
			nilRegistry: true,
			expectError: "no callout registry is configured",
			expectCalls: 0,
		},
		{
			name:        "server failure surfaces the transport error",
			box:         newBox("test-adapter", true),
			status:      http.StatusInternalServerError,
			expectError: "transient failure",
			expectCalls: 1,
		},
		{
			name:        "no annotation and no csi mounts - gate skipped entirely",
			box:         newBox("", false),
			expectError: "",
			expectCalls: 0,
		},
		{
			// The gate is armed by the annotation alone: even without CSI
			// mounts a stamped sandbox must wait for the adapter's approval.
			name:        "annotation without csi mounts - gate still invoked",
			box:         newBox("test-adapter", false),
			approved:    true,
			expectError: "",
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

			c := fake.NewClientBuilder().WithScheme(sch).Build()
			initializer := &defaultSandboxInitializer{
				client:          c,
				apiReader:       c,
				storageRegistry: storages.NewStorageProvider(),
				recorder:        record.NewFakeRecorder(10),
				externalGate:    reg,
			}

			err := initializer.Initialize(t.Context(), tt.box, &agentsv1alpha1.SandboxStatus{})
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.expectCalls, calls.Load())
			if tt.wantParams != nil {
				require.Len(t, bodies, 1)
				assert.Equal(t, tt.wantParams, bodies[0].Parameters)
			}
		})
	}
}
