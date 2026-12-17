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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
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
	"github.com/openkruise/agents/pkg/externalhook"
)

// TestInitializeExternalCalloutGate exercises the external webhook gate wiring
// in Initialize: only sandboxes armed with the external-sandbox-webhook
// trigger wait for approval, the trigger may live in annotations or labels,
// an unavailable adapter or nil registry fails fast, a declined/failed
// webhook stops initialization before any mount work, and an approval lets
// the flow continue untouched. The external service is a plain HTTP test
// server: mTLS transport behavior is covered in pkg/externalhook tests.
func TestInitializeExternalCalloutGate(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(sch))
	require.NoError(t, agentsv1alpha1.AddToScheme(sch))

	const mountAnnotation = `[{"pvName":"non-existent-pv","mountPath":"/data"}]`

	newBox := func(armed bool, withMounts bool, extraAnnotations ...map[string]string) *agentsv1alpha1.Sandbox {
		annotations := map[string]string{}
		if armed {
			annotations[agentsv1alpha1.AnnotationExternalSandboxWebhook] = agentsv1alpha1.True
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
	armedByLabel := func() *agentsv1alpha1.Sandbox {
		box := newBox(false, true)
		box.Labels[agentsv1alpha1.AnnotationExternalSandboxWebhook] = agentsv1alpha1.True
		return box
	}

	tests := []struct {
		name        string
		box         *agentsv1alpha1.Sandbox
		adapterName string
		approved    bool
		status      int
		nilRegistry bool
		expectError string
		expectCalls int32
	}{
		{
			name:        "webhook not armed - gate skipped entirely",
			box:         newBox(false, true),
			expectError: "failed to generate csi mount options config",
			expectCalls: 0,
		},
		{
			name:        "approved - initialization continues past the gate",
			box:         newBox(true, true),
			approved:    true,
			expectError: "failed to generate csi mount options config",
			expectCalls: 1,
		},
		{
			name:        "armed via label - gate still invoked",
			box:         armedByLabel(),
			approved:    true,
			expectError: "failed to generate csi mount options config",
			expectCalls: 1,
		},
		{
			name: "tenant network parameters stay reserved and are not sent yet",
			box: newBox(true, true, map[string]string{
				agentsv1alpha1.NetworkAnnotationPrefix + "extra-security-group-ids": "sg-abc123",
			}),
			approved:    true,
			expectError: "failed to generate csi mount options config",
			expectCalls: 1,
		},
		{
			name:        "declined - initialization stops before any mount work",
			box:         newBox(true, true),
			approved:    false,
			expectError: "callout did not approve",
			expectCalls: 1,
		},
		{
			name:        "registry without the default adapter fails fast",
			box:         newBox(true, true),
			adapterName: "some-other-adapter",
			approved:    true,
			expectError: "not registered",
			expectCalls: 0,
		},
		{
			name:        "nil registry fails fast",
			box:         newBox(true, true),
			approved:    true,
			nilRegistry: true,
			expectError: "no callout registry is configured",
			expectCalls: 0,
		},
		{
			name:        "server failure surfaces the transport error",
			box:         newBox(true, true),
			status:      http.StatusInternalServerError,
			expectError: "transient failure",
			expectCalls: 1,
		},
		{
			name:        "not armed and no csi mounts - gate skipped entirely",
			box:         newBox(false, false),
			expectError: "",
			expectCalls: 0,
		},
		{
			// The gate is armed by the webhook trigger alone: even without CSI
			// mounts a stamped sandbox must wait for approval.
			name:        "armed without csi mounts - gate still invoked",
			box:         newBox(true, false),
			approved:    true,
			expectError: "",
			expectCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adapterName := tt.adapterName
			if adapterName == "" {
				adapterName = externalhook.DefaultAdapterName
			}
			var calls atomic.Int32
			var mu sync.Mutex
			var bodies []externalhook.Request
			srv, caPEM := newGateTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var body externalhook.Request
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				bodies = append(bodies, body)
				mu.Unlock()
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

			var reg *externalhook.Registry
			if !tt.nilRegistry {
				var err error
				reg, err = externalhook.NewRegistry([]externalhook.Adapter{{
					Name:       adapterName,
					Endpoint:   srv.URL + "/api/v1/notify",
					Timeout:    5 * time.Second,
					CACertPEM:  caPEM,
					ServerName: "127.0.0.1",
				}}, externalhook.DefaultMaxInflight, externalhook.DefaultTimeout, nil)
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
			mu.Lock()
			got := append([]externalhook.Request(nil), bodies...)
			mu.Unlock()
			for _, body := range got {
				assert.Nil(t, body.Parameters, "parameters are protocol-reserved, not sent in phase 1")
			}
		})
	}
}

// newGateTLSServer builds a self-signed CA and server certificate for
// 127.0.0.1 so gate wiring tests can construct a strict https adapter.
func newGateTLSServer(t *testing.T, handler http.Handler) (*httptest.Server, []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "gate-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "gate-test-server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	require.NoError(t, err)
	srvKeyDER, err := x509.MarshalECPrivateKey(srvKey)
	require.NoError(t, err)
	cert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: srvKeyDER}),
	)
	require.NoError(t, err)

	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, caPEM
}
