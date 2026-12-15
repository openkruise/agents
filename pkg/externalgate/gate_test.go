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

package externalgate

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testCA struct {
	certPEM []byte
	caCert  *x509.Certificate
	caKey   *ecdsa.PrivateKey
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "callout test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCA{
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		caCert:  cert,
		caKey:   key,
	}
}

func (ca *testCA) issue(t *testing.T, cn string, usage x509.ExtKeyUsage) *tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.caCert, &key.PublicKey, ca.caKey)
	require.NoError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	return &cert
}

// newMTLSServer starts an httptest TLS server requiring and verifying client
// certificates issued by ca.
func newMTLSServer(t *testing.T, ca *testCA, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	serverCert := ca.issue(t, "callout test server", x509.ExtKeyUsageServerAuth)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(ca.certPEM))
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{*serverCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		MinVersion:   tls.VersionTLS12,
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func testRegistry(t *testing.T, ca *testCA, srv *httptest.Server, maxInflight int64, timeout time.Duration, opts ...func(*Adapter)) *Registry {
	t.Helper()
	clientCert := ca.issue(t, "callout test client", x509.ExtKeyUsageClientAuth)
	adapter := Adapter{
		Name:       "test-adapter",
		Endpoint:   srv.URL + "/api/v1/notify",
		CACertPEM:  ca.certPEM,
		ClientCert: clientCert,
		Timeout:    timeout,
	}
	for _, opt := range opts {
		opt(&adapter)
	}
	reg, err := NewRegistry([]Adapter{adapter}, maxInflight, DefaultTimeout)
	require.NoError(t, err)
	return reg
}

func TestEnabled(t *testing.T) {
	const key = "agents.kruise.io/external-sandbox-webhook"
	tests := []struct {
		name        string
		annotations map[string]string
		labels      map[string]string
		want        bool
	}{
		{name: "neither set"},
		{name: "annotation true", annotations: map[string]string{key: "true"}, want: true},
		{name: "label true", labels: map[string]string{key: "true"}, want: true},
		{name: "annotation false", annotations: map[string]string{key: "false"}, want: false},
		{name: "annotation wins with case-insensitive value", annotations: map[string]string{key: "TRUE"}, want: true},
		{name: "label false overrides nothing", labels: map[string]string{key: "false"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, Enabled(key, tt.annotations, tt.labels))
		})
	}
}

func TestParametersFrom(t *testing.T) {
	const prefix = "network.agents.alibabacloud.com/"
	tests := []struct {
		name        string
		annotations map[string]string
		labels      map[string]string
		want        map[string]string
	}{
		{
			name:        "no matches returns nil",
			annotations: map[string]string{"app": "x"},
			labels:      map[string]string{"env": "y"},
			want:        nil,
		},
		{
			name:        "annotation carried with prefix stripped",
			annotations: map[string]string{prefix + "extra-security-group-ids": "sg-1"},
			want:        map[string]string{"extra-security-group-ids": "sg-1"},
		},
		{
			name:   "label carried with prefix stripped",
			labels: map[string]string{prefix + "agent-name": "agent-1"},
			want:   map[string]string{"agent-name": "agent-1"},
		},
		{
			name:        "annotation wins over label for the same key",
			annotations: map[string]string{prefix + "extra-security-group-ids": "sg-anno"},
			labels:      map[string]string{prefix + "extra-security-group-ids": "sg-label"},
			want:        map[string]string{"extra-security-group-ids": "sg-anno"},
		},
		{
			name:        "empty values skipped",
			annotations: map[string]string{prefix + "k": ""},
			labels:      map[string]string{prefix + "k2": "v2"},
			want:        map[string]string{"k2": "v2"},
		},
		{
			name:        "other prefixes ignored",
			annotations: map[string]string{"agents.kruise.io/lock": "x", "network.other.io/k": "v"},
			want:        nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ParametersFrom(tt.annotations, tt.labels, prefix))
		})
	}
}

func TestRegistryInvoke(t *testing.T) {
	ca := newTestCA(t)
	req := Request{Name: "sbx-1", ID: "uid-1", Namespace: "ns-1"}

	newServer := func(t *testing.T, handler http.HandlerFunc) *httptest.Server {
		return newMTLSServer(t, ca, handler)
	}

	t.Run("approved", func(t *testing.T) {
		var bodies []Request
		var methods, paths, contentTypes []string
		srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
			var body Request
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			bodies = append(bodies, body)
			methods = append(methods, r.Method)
			paths = append(paths, r.URL.Path)
			contentTypes = append(contentTypes, r.Header.Get("Content-Type"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"message":"success","requestId":"` + body.RequestID + `","approved":true}`))
		})
		reg := testRegistry(t, ca, srv, 2, 5*time.Second)

		require.NoError(t, reg.Invoke(t.Context(), "test-adapter", req))
		require.NoError(t, reg.Invoke(t.Context(), "test-adapter", req))

		require.Len(t, bodies, 2)
		assert.Equal(t, "sbx-1", bodies[0].Name)
		assert.Equal(t, "uid-1", bodies[0].ID)
		assert.Equal(t, "ns-1", bodies[0].Namespace)
		assert.NotEmpty(t, bodies[0].RequestID)
		// The request ID is per-call and never reused: the protocol has no
		// idempotency key and retries mint a new value.
		assert.NotEqual(t, bodies[0].RequestID, bodies[1].RequestID)
		assert.Equal(t, []string{http.MethodPost, http.MethodPost}, methods)
		assert.Equal(t, []string{"/api/v1/notify", "/api/v1/notify"}, paths)
		assert.Equal(t, []string{"application/json", "application/json"}, contentTypes)
	})

	t.Run("declined", func(t *testing.T) {
		srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":40001,"message":"tenant not allowed","approved":false}`))
		})
		reg := testRegistry(t, ca, srv, 2, 5*time.Second)
		err := reg.Invoke(t.Context(), "test-adapter", req)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrNotApproved))
		assert.Contains(t, err.Error(), "tenant not allowed")
	})

	t.Run("success response without approved field is a refusal", func(t *testing.T) {
		srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"code":0,"message":"success"}`))
		})
		reg := testRegistry(t, ca, srv, 2, 5*time.Second)
		err := reg.Invoke(t.Context(), "test-adapter", req)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrNotApproved))
	})

	t.Run("undecodable success response", func(t *testing.T) {
		srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`<html>not json</html>`))
		})
		reg := testRegistry(t, ca, srv, 2, 5*time.Second)
		err := reg.Invoke(t.Context(), "test-adapter", req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "undecodable success response")
	})

	statusCases := []struct {
		status   int
		response string
		expect   string
	}{
		{http.StatusBadRequest, `{"code":40001,"message":"invalid parameter: name","approved":false}`, "rejected the request (HTTP 400)"},
		{http.StatusForbidden, `{"code":40300,"message":"mTLS identity rejected"}`, "rejected the request (HTTP 403)"},
		{http.StatusInternalServerError, `{"code":50000,"message":"boom"}`, "transient failure (HTTP 500)"},
		{http.StatusGatewayTimeout, `{"code":50400,"message":"slow"}`, "transient failure (HTTP 504)"},
	}
	for _, tc := range statusCases {
		t.Run(fmt.Sprintf("status %d", tc.status), func(t *testing.T) {
			srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.response))
			})
			reg := testRegistry(t, ca, srv, 2, 5*time.Second)
			err := reg.Invoke(t.Context(), "test-adapter", req)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.expect)
			assert.Contains(t, err.Error(), "test-adapter")
		})
	}

	t.Run("timeout", func(t *testing.T) {
		srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(500 * time.Millisecond)
		})
		reg := testRegistry(t, ca, srv, 2, 5*time.Second, func(a *Adapter) { a.Timeout = 50 * time.Millisecond })
		err := reg.Invoke(t.Context(), "test-adapter", req)
		require.Error(t, err)
		assert.True(t, errors.Is(err, context.DeadlineExceeded))
	})

	t.Run("unknown adapter", func(t *testing.T) {
		srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
			t.Fatal("server must not be reached")
		})
		reg := testRegistry(t, ca, srv, 2, 5*time.Second)
		err := reg.Invoke(t.Context(), "ghost", req)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrAdapterNotFound))
	})

	t.Run("nil registry", func(t *testing.T) {
		var reg *Registry
		err := reg.Invoke(t.Context(), "test-adapter", req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not configured")
	})

	t.Run("in-flight limit", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
			close(entered)
			<-release
			_, _ = w.Write([]byte(`{"code":0,"message":"success","approved":true}`))
		})
		reg := testRegistry(t, ca, srv, 1, 5*time.Second)

		firstDone := make(chan error, 1)
		go func() {
			firstDone <- reg.Invoke(context.Background(), "test-adapter", req)
		}()
		<-entered

		// No slot is free: the invoke fails immediately with a sentinel so
		// callers requeue instead of blocking a worker on the semaphore.
		err := reg.Invoke(context.Background(), "test-adapter", req)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrInFlightLimit))

		close(release)
		require.NoError(t, <-firstDone)
	})
}

func TestRegistryLookup(t *testing.T) {
	ca := newTestCA(t)
	srv := newMTLSServer(t, ca, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","approved":true}`))
	})
	reg := testRegistry(t, ca, srv, 2, 5*time.Second)

	adapter, ok := reg.Lookup("test-adapter")
	require.True(t, ok)
	assert.Equal(t, "test-adapter", adapter.Name)
	_, ok = reg.Lookup("ghost")
	assert.False(t, ok)
	assert.Equal(t, 1, reg.Len())
}

func TestLoad(t *testing.T) {
	ca := newTestCA(t)
	serverCert := ca.issue(t, "callout test server", x509.ExtKeyUsageServerAuth)
	clientCert := ca.issue(t, "callout test client", x509.ExtKeyUsageClientAuth)

	writePEM := func(t *testing.T, name string, blocks ...*pem.Block) string {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, name)
		var raw []byte
		for _, b := range blocks {
			raw = append(raw, pem.EncodeToMemory(b)...)
		}
		require.NoError(t, os.WriteFile(path, raw, 0o600))
		return path
	}
	caFile := writePEM(t, "ca.crt", &pem.Block{Type: "CERTIFICATE", Bytes: ca.caCert.Raw})
	certFile := writePEM(t, "client.crt", &pem.Block{Type: "CERTIFICATE", Bytes: clientCert.Certificate[0]})
	keyFile := writePEM(t, "client.key", &pem.Block{Type: "EC PRIVATE KEY", Bytes: clientKeyDER(t, clientCert)})

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","approved":true}`))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{*serverCert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	const configTemplate = `
adapters:
- name: suite
  endpoint: %s/api/v1/notify
  caFile: %s
  certFile: %s
  keyFile: %s
  timeout: 3s
`
	configPath := filepath.Join(t.TempDir(), "callout.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte(fmt.Sprintf(configTemplate, srv.URL, caFile, certFile, keyFile)), 0o600))

	reg, err := Load(configPath, 8, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, reg.Len())
	require.NoError(t, reg.Invoke(t.Context(), "suite", Request{Name: "sbx", ID: "uid", Namespace: "ns"}))
}

func clientKeyDER(t *testing.T, cert *tls.Certificate) []byte {
	t.Helper()
	key, ok := cert.PrivateKey.(*ecdsa.PrivateKey)
	require.True(t, ok)
	der, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return der
}

func TestLoadErrors(t *testing.T) {
	ca := newTestCA(t)
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(caFile, ca.certPEM, 0o600))
	garbageFile := filepath.Join(t.TempDir(), "garbage.pem")
	require.NoError(t, os.WriteFile(garbageFile, []byte("not a pem"), 0o600))
	clientCert := ca.issue(t, "error-test-client", x509.ExtKeyUsageClientAuth)
	certFile := filepath.Join(t.TempDir(), "client.crt")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: clientCert.Certificate[0]}), 0o600))
	keyFile := filepath.Join(t.TempDir(), "client.key")
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: clientKeyDER(t, clientCert)}), 0o600))

	const endpoint = "https://suite.sandbox-system.svc.cluster.local:8443/api/v1/notify"
	certs := fmt.Sprintf("\n  certFile: %s\n  keyFile: %s\n", certFile, keyFile)

	tests := []struct {
		name   string
		config string
		expect string
	}{
		{
			name:   "missing file",
			config: "",
			expect: "failed to read callout config",
		},
		{
			name:   "malformed yaml",
			config: "adapters: [",
			expect: "failed to parse callout config",
		},
		{
			name:   "duplicate adapter names",
			config: fmt.Sprintf("adapters:\n- name: suite\n  endpoint: %s%s- name: suite\n  endpoint: %s%s", endpoint, certs, endpoint, certs),
			expect: "duplicate callout adapter name",
		},
		{
			name:   "missing name",
			config: fmt.Sprintf("adapters:\n- endpoint: %s%s", endpoint, certs),
			expect: "name is required",
		},
		{
			name:   "bad endpoint",
			config: "adapters:\n- name: suite\n  endpoint: not-a-url\n",
			expect: "not a valid https URL",
		},
		{
			name:   "http endpoint rejected",
			config: fmt.Sprintf("adapters:\n- name: suite\n  endpoint: http://suite.sandbox-system.svc.cluster.local:8080/api/v1/notify%s", certs),
			expect: "not a valid https URL",
		},
		{
			name:   "missing client certificate",
			config: "adapters:\n- name: suite\n  endpoint: " + endpoint + "\n",
			expect: "certFile and keyFile are required for client authentication",
		},
		{
			name:   "cert without key",
			config: fmt.Sprintf("adapters:\n- name: suite\n  endpoint: %s\n  certFile: %s\n", endpoint, certFile),
			expect: "certFile and keyFile are required for client authentication",
		},
		{
			name:   "bad timeout",
			config: fmt.Sprintf("adapters:\n- name: suite\n  endpoint: %s%s  timeout: not-a-duration\n", endpoint, certs),
			expect: "invalid timeout",
		},
		{
			name:   "unparsable ca pem",
			config: fmt.Sprintf("adapters:\n- name: suite\n  endpoint: %s\n  caFile: %s%s", endpoint, garbageFile, certs),
			expect: "no parseable certificates",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "callout.yaml")
			if tt.config != "" {
				require.NoError(t, os.WriteFile(path, []byte(tt.config), 0o600))
			}
			_, err := Load(path, 8, time.Minute)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.expect)
		})
	}
}

func TestRegistryWithServerNameOverride(t *testing.T) {
	ca := newTestCA(t)
	serverCert := ca.issue(t, "callout test server", x509.ExtKeyUsageServerAuth)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","approved":true}`))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{*serverCert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	// The adapter's ServerName must be verified against the presented
	// certificate; an unrelated name must fail the handshake.
	clientCert := ca.issue(t, "callout test client", x509.ExtKeyUsageClientAuth)
	mkRegistry := func(serverName string) *Registry {
		reg, err := NewRegistry([]Adapter{{
			Name:       "suite",
			Endpoint:   srv.URL + "/api/v1/notify",
			ServerName: serverName,
			CACertPEM:  ca.certPEM,
			ClientCert: clientCert,
		}}, 2, DefaultTimeout)
		require.NoError(t, err)
		return reg
	}

	require.NoError(t, mkRegistry("127.0.0.1").Invoke(t.Context(), "suite", Request{Name: "sbx", ID: "uid", Namespace: "ns"}))
	err := mkRegistry("wrong-name.example.com").Invoke(t.Context(), "suite", Request{Name: "sbx", ID: "uid", Namespace: "ns"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "request failed")
}
