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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/externalhook"
)

// TestWaitExternalCallout covers the claim-time gate primitive: the webhook
// trigger (annotation or label) arms it, an unknown adapter or nil registry
// fails fast, and the adapter's response decides. The external service is a
// plain HTTP test server; mTLS transport behavior is covered in
// pkg/externalhook tests.
func TestWaitExternalCallout(t *testing.T) {
	newBox := func(armed bool, armedByLabel bool, extraAnnotations ...map[string]string) *v1alpha1.Sandbox {
		annotations := map[string]string{}
		labels := map[string]string{}
		if armed {
			annotations[v1alpha1.AnnotationExternalSandboxWebhook] = v1alpha1.True
		}
		if armedByLabel {
			labels[v1alpha1.AnnotationExternalSandboxWebhook] = v1alpha1.True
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
				Labels:      labels,
				Annotations: annotations,
			},
		}
	}

	tests := []struct {
		name        string
		box         *v1alpha1.Sandbox
		adapterName string
		approved    bool
		status      int
		nilRegistry bool
		expectError string
		expectCalls int32
	}{
		{
			name:     "webhook not armed - gate skipped",
			box:      newBox(false, false),
			approved: true,
		},
		{
			name:        "armed via annotation - request carries sandbox identity",
			box:         newBox(true, false),
			approved:    true,
			expectCalls: 1,
		},
		{
			name:        "armed via label - gate still invoked",
			box:         newBox(false, true),
			approved:    true,
			expectCalls: 1,
		},
		{
			name: "tenant network parameters stay reserved and are not sent yet",
			box: newBox(true, false, map[string]string{
				v1alpha1.NetworkAnnotationPrefix + "extra-security-group-ids": "sg-abc123",
			}),
			approved:    true,
			expectCalls: 1,
		},
		{
			name:        "declined",
			box:         newBox(true, false),
			approved:    false,
			expectError: "callout did not approve",
			expectCalls: 1,
		},
		{
			name:        "registry without the default adapter fails fast",
			box:         newBox(true, false),
			adapterName: "some-other-adapter",
			approved:    true,
			expectError: "not registered",
			expectCalls: 0,
		},
		{
			name:        "nil registry fails fast",
			box:         newBox(true, false),
			approved:    true,
			nilRegistry: true,
			expectError: "no callout registry is configured",
			expectCalls: 0,
		},
		{
			name:        "server failure surfaces the transport error",
			box:         newBox(true, false),
			status:      http.StatusInternalServerError,
			expectError: "transient failure",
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

			err := WaitForExternalApproval(t.Context(), klog.Background(), tt.box, reg)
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
				assert.Equal(t, "sbx-1", body.Name)
				assert.Equal(t, "uid-1", body.ID)
				assert.Equal(t, "default", body.Namespace)
				assert.NotEmpty(t, body.RequestID)
				assert.Nil(t, body.Parameters, "parameters are protocol-reserved, not sent in phase 1")
			}
		})
	}
}

// newGateTLSConfig builds a self-signed CA and server certificate for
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
