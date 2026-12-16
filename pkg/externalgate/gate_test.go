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
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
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
	reg, err := NewRegistry([]Adapter{adapter}, maxInflight, DefaultTimeout, nil)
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

func TestResolveTrigger(t *testing.T) {
	const newKey = "agents.kruise.io/external-sandbox-webhook"
	const legacyKey = "agents.kruise.io/external-callout"

	t.Run("unarmed", func(t *testing.T) {
		_, armed := ResolveTrigger(newKey, legacyKey, nil, nil)
		assert.False(t, armed)
	})

	t.Run("new trigger keys the well-known adapter", func(t *testing.T) {
		name, armed := ResolveTrigger(newKey, legacyKey, map[string]string{newKey: "true"}, nil)
		require.True(t, armed)
		assert.Equal(t, DefaultAdapterName, name)
	})

	t.Run("legacy trigger keeps pre-existing adapter names", func(t *testing.T) {
		name, armed := ResolveTrigger(newKey, legacyKey, map[string]string{legacyKey: "legacy-adapter"}, nil)
		require.True(t, armed)
		assert.Equal(t, "legacy-adapter", name)
	})

	t.Run("new trigger wins over the legacy one", func(t *testing.T) {
		annotations := map[string]string{newKey: "true", legacyKey: "legacy-adapter"}
		name, armed := ResolveTrigger(newKey, legacyKey, annotations, nil)
		require.True(t, armed)
		assert.Equal(t, DefaultAdapterName, name)
	})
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

	t.Run("multiple accepted prefixes during migration", func(t *testing.T) {
		annotations := map[string]string{
			"network.agents.kruise.io/extra-security-group-ids":        "sg-1",
			"network.agents.alibabacloud.com/extra-security-group-ids": "sg-2",
		}
		got := ParametersFrom(annotations, nil,
			"network.agents.kruise.io/", "network.agents.alibabacloud.com/")
		// The earliest listed prefix wins deterministically; annotations win
		// over labels within one prefix.
		assert.Equal(t, map[string]string{"extra-security-group-ids": "sg-1"}, got)
	})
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

	t.Run("tenant parameters never ride the wire", func(t *testing.T) {
		srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
			var body map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if _, ok := body["parameters"]; ok {
				t.Error("parameters must be omitted from the wire body")
			}
			_, _ = w.Write([]byte(`{"code":0,"message":"success","approved":true}`))
		})
		reg := testRegistry(t, ca, srv, 2, 5*time.Second)
		req := req
		req.Parameters = map[string]string{"extra-security-group-ids": "sg-1"}
		require.NoError(t, reg.Invoke(t.Context(), "test-adapter", req))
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
		{http.StatusRequestTimeout, `{"code":40800,"message":"adapter busy"}`, "transient failure (HTTP 408)"},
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

	t.Run("context cancellation mid-call never approves", func(t *testing.T) {
		entered := make(chan struct{})
		srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
			close(entered)
			select {
			case <-time.After(10 * time.Second):
			case <-t.Context().Done():
			}
			_, _ = w.Write([]byte(`{"code":0,"message":"success","approved":true}`))
		})
		reg := testRegistry(t, ca, srv, 2, 5*time.Second)
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			<-entered
			cancel()
		}()
		err := reg.Invoke(ctx, "test-adapter", req)
		require.Error(t, err)
		assert.True(t, errors.Is(err, context.Canceled))
	})

	t.Run("https to http redirect is never followed", func(t *testing.T) {
		var plaintextHits atomic.Int32
		plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			plaintextHits.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"message":"success","approved":true}`))
		}))
		defer plainSrv.Close()
		srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plainSrv.URL+"/api/v1/notify", http.StatusTemporaryRedirect)
		})
		reg := testRegistry(t, ca, srv, 2, 5*time.Second)
		err := reg.Invoke(t.Context(), "test-adapter", req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "rejected the request (HTTP 307)")
		assert.Zero(t, plaintextHits.Load())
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

		err := reg.Invoke(t.Context(), "test-adapter", req)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrInFlightLimit))
		assert.Contains(t, err.Error(), "in-flight limit")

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

	reg, err := Load(configPath, 8, time.Minute, nil)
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

	const endpoint = "https://suite.sandbox-system.svc.cluster.local:8443/api/v1/notify"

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
			config: fmt.Sprintf("adapters:\n- name: suite\n  endpoint: %s\n- name: suite\n  endpoint: %s\n", endpoint, endpoint),
			expect: "duplicate callout adapter name",
		},
		{
			name:   "missing name",
			config: fmt.Sprintf("adapters:\n- endpoint: %s\n", endpoint),
			expect: "name is required",
		},
		{
			name:   "bad endpoint",
			config: "adapters:\n- name: suite\n  endpoint: not-a-url\n",
			expect: "not a valid https URL",
		},
		{
			name:   "cert without key",
			config: fmt.Sprintf("adapters:\n- name: suite\n  endpoint: %s\n  certFile: %s\n", endpoint, caFile),
			expect: "certFile and keyFile must be provided together",
		},
		{
			name:   "bad timeout",
			config: fmt.Sprintf("adapters:\n- name: suite\n  endpoint: %s\n  timeout: not-a-duration\n", endpoint),
			expect: "invalid timeout",
		},
		{
			name:   "unparsable ca pem",
			config: fmt.Sprintf("adapters:\n- name: suite\n  endpoint: %s\n  caFile: %s\n", endpoint, garbageFile),
			expect: "no parseable certificates",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "callout.yaml")
			if tt.config != "" {
				require.NoError(t, os.WriteFile(path, []byte(tt.config), 0o600))
			}
			_, err := Load(path, 8, time.Minute, nil)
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
		}}, 2, DefaultTimeout, nil)
		require.NoError(t, err)
		return reg
	}

	require.NoError(t, mkRegistry("127.0.0.1").Invoke(t.Context(), "suite", Request{Name: "sbx", ID: "uid", Namespace: "ns"}))
	err := mkRegistry("wrong-name.example.com").Invoke(t.Context(), "suite", Request{Name: "sbx", ID: "uid", Namespace: "ns"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "request failed")
}

type fakeStrategy struct {
	ips        []string
	secrets    map[string]map[string][]byte
	secretErr  error
	configMaps map[string]map[string]string
}

func (f *fakeStrategy) ResolveEndpoints(_ context.Context, _, _ string) ([]string, error) {
	return f.ips, nil
}

func (f *fakeStrategy) SecretData(_ context.Context, namespace, name string) (map[string][]byte, error) {
	return f.secrets[namespace+"/"+name], f.secretErr
}

func (f *fakeStrategy) ConfigMapData(_ context.Context, namespace, name, key string) (string, error) {
	raw, ok := f.configMaps[namespace+"/"+name][key]
	if !ok {
		return "", fmt.Errorf("get configmap %s/%s: missing key %q", namespace, name, key)
	}
	return raw, nil
}

// newPlainTLSServer serves over TLS without client authentication, using the
// test CA so adapters can pin it via CACertPEM with the IP SAN.
func newPlainTLSServer(t *testing.T, ca *testCA, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	serverCert := ca.issue(t, "service test server", x509.ExtKeyUsageServerAuth)
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{*serverCert}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func addrOf(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return u.Hostname()
}

func portOf(t *testing.T, srv *httptest.Server) int32 {
	t.Helper()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(u.Host)
	require.NoError(t, err)
	p, err := strconv.Atoi(port)
	require.NoError(t, err)
	return int32(p)
}

func TestRegistryInvokeService(t *testing.T) {
	ca := newTestCA(t)
	req := Request{Name: "sbx-1", ID: "uid-1", Namespace: "ns-1"}
	newRegistry := func(t *testing.T, strategy *fakeStrategy, srv *httptest.Server, adapter Adapter) *Registry {
		t.Helper()
		adapter.Name = DefaultAdapterName
		adapter.Service = &ServiceRef{
			Namespace:  "sandbox-system",
			Name:       "external-sandbox-webhook",
			Path:       "/api/v1/notify",
			TargetPort: portOf(t, srv),
		}
		adapter.ServerName = "127.0.0.1"
		adapter.CACertPEM = ca.certPEM
		reg, err := NewRegistry([]Adapter{adapter}, 2, 5*time.Second, strategy)
		require.NoError(t, err)
		return reg
	}

	t.Run("transient failure rolls over to the next endpoint", func(t *testing.T) {
		// All endpoints of one service share a single targetPort, so model the
		// rollover loop with one listener that fails the first attempt and
		// succeeds on the next: the transient outcome must make the loop try
		// the next endpoint instead of giving up.
		var calls atomic.Int32
		srv := newPlainTLSServer(t, ca, func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"message":"success","approved":true}`))
		})
		ip := addrOf(t, srv)
		strategy := &fakeStrategy{ips: []string{ip, ip}}
		reg := newRegistry(t, strategy, srv, Adapter{})
		require.NoError(t, reg.Invoke(t.Context(), DefaultAdapterName, req))
		assert.Equal(t, int32(2), calls.Load())
	})

	t.Run("refusal is definitive and does not roll over", func(t *testing.T) {
		var declined, unused atomic.Int32
		declineSrv := newPlainTLSServer(t, ca, func(w http.ResponseWriter, _ *http.Request) {
			declined.Add(1)
			_, _ = w.Write([]byte(`{"code":40001,"message":"declined","approved":false}`))
		})
		unusedSrv := newPlainTLSServer(t, ca, func(w http.ResponseWriter, _ *http.Request) {
			unused.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"message":"success","approved":true}`))
		})
		strategy := &fakeStrategy{ips: []string{addrOf(t, declineSrv), addrOf(t, unusedSrv)}}
		reg := newRegistry(t, strategy, declineSrv, Adapter{})
		err := reg.Invoke(t.Context(), DefaultAdapterName, req)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrNotApproved))
		assert.Equal(t, int32(1), declined.Load())
		assert.Zero(t, unused.Load())
	})

	t.Run("all endpoints transiently failing aggregates", func(t *testing.T) {
		s1 := newPlainTLSServer(t, ca, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
		s2 := newPlainTLSServer(t, ca, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
		strategy := &fakeStrategy{ips: []string{addrOf(t, s1), addrOf(t, s2)}}
		reg := newRegistry(t, strategy, s1, Adapter{})
		err := reg.Invoke(t.Context(), DefaultAdapterName, req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "all 2 endpoints failed")
	})

	t.Run("no ready endpoints", func(t *testing.T) {
		srv := newPlainTLSServer(t, ca, func(w http.ResponseWriter, _ *http.Request) {
			t.Error("must not be called")
		})
		strategy := &fakeStrategy{}
		reg := newRegistry(t, strategy, srv, Adapter{})
		err := reg.Invoke(t.Context(), DefaultAdapterName, req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "has no ready endpoints")
	})

	t.Run("bearer token rides every attempt", func(t *testing.T) {
		var got atomic.Value
		srv := newPlainTLSServer(t, ca, func(w http.ResponseWriter, r *http.Request) {
			got.Store(r.Header.Get("Authorization"))
			_, _ = w.Write([]byte(`{"code":0,"message":"success","approved":true}`))
		})
		strategy := &fakeStrategy{ips: []string{addrOf(t, srv)}}
		reg := newRegistry(t, strategy, srv, Adapter{Token: "test-bearer"})
		require.NoError(t, reg.Invoke(t.Context(), DefaultAdapterName, req))
		assert.Equal(t, "Bearer test-bearer", got.Load())
	})

	t.Run("plain http with bearer token only", func(t *testing.T) {
		var gotAuth atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth.Store(r.Header.Get("Authorization"))
			_, _ = w.Write([]byte(`{"code":0,"message":"success","approved":true}`))
		}))
		defer srv.Close()
		strategy := &fakeStrategy{ips: []string{addrOf(t, srv)}}
		reg, err := NewRegistry([]Adapter{{
			Name:    DefaultAdapterName,
			Token:   "plain-bearer",
			Service: &ServiceRef{Namespace: "sandbox-system", Name: "mock", Path: "/api/v1/notify", TargetPort: portOf(t, srv), Scheme: "http"},
		}}, 2, 5*time.Second, strategy)
		require.NoError(t, err)
		require.NoError(t, reg.Invoke(t.Context(), DefaultAdapterName, req))
		assert.Equal(t, "Bearer plain-bearer", gotAuth.Load())
	})
}

func TestRegistryDynamicConfig(t *testing.T) {
	oldTTL := DynamicConfigTTL
	DynamicConfigTTL = 10 * time.Millisecond
	t.Cleanup(func() { DynamicConfigTTL = oldTTL })

	var approved atomic.Bool
	approved.Store(true)
	ca := newTestCA(t)
	srv := newPlainTLSServer(t, ca, func(w http.ResponseWriter, _ *http.Request) {
		if approved.Load() {
			_, _ = w.Write([]byte(`{"code":0,"message":"success","approved":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":40001,"message":"declined","approved":false}`))
	})
	caPath := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(caPath, ca.certPEM, 0o600))

	adapters := fmt.Sprintf("adapters:\n- name: %s\n  endpoint: %s/api/v1/notify\n  caFile: %s\n", DefaultAdapterName, srv.URL, caPath)
	cfg := `dynamicConfig:
  configMapRef:
    namespace: tenant-ns
    name: gate-adapters
    key: adapters.yaml
defaults:
  timeout: 5s
`
	path := filepath.Join(t.TempDir(), "callout.yaml")
	require.NoError(t, os.WriteFile(path, []byte(cfg), 0o600))
	strategy := &fakeStrategy{configMaps: map[string]map[string]string{
		"tenant-ns/gate-adapters": {"adapters.yaml": adapters},
	}}
	reg, err := Load(path, 8, time.Minute, strategy)
	require.NoError(t, err)
	ns, name, key, ok := reg.DynamicSource()
	require.True(t, ok)
	assert.Equal(t, "tenant-ns/gate-adapters:adapters.yaml", ns+"/"+name+":"+key)

	req := Request{Name: "sbx-1", ID: "uid-1", Namespace: "ns-1"}
	require.NoError(t, reg.Invoke(t.Context(), DefaultAdapterName, req))

	// A tenant edit flips the verdict once the TTL expires, without a restart.
	approved.Store(false)
	require.Eventually(t, func() bool {
		return errors.Is(reg.Invoke(t.Context(), DefaultAdapterName, req), ErrNotApproved)
	}, time.Second, 5*time.Millisecond)

	// A missing ConfigMap surfaces before any adapter lookup.
	strategy.configMaps = nil
	require.Eventually(t, func() bool {
		return strings.Contains(reg.Invoke(t.Context(), DefaultAdapterName, req).Error(), "unavailable")
	}, time.Second, 5*time.Millisecond)

	// An empty registry cannot approve: the well-known name must exist.
	strategy.configMaps = map[string]map[string]string{
		"tenant-ns/gate-adapters": {"adapters.yaml": "adapters: []\n"},
	}
	require.Eventually(t, func() bool {
		err := reg.Invoke(t.Context(), DefaultAdapterName, req)
		return errors.Is(err, ErrAdapterNotFound)
	}, time.Second, 5*time.Millisecond)
}

func TestAdapterConfigSelfHostedService(t *testing.T) {
	ca := newTestCA(t)
	clientCert := ca.issue(t, "self-hosted client", x509.ExtKeyUsageClientAuth)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: clientCert.Certificate[0]})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: clientKeyDER(t, clientCert)})
	config := fmt.Sprintf(`
adapters:
- name: securitygroup
  provider: SelfHostedService
  selfHostedService:
    service:
      namespace: sandbox-system
      name: external-sandbox-webhook
      path: /api/v1/notify
      targetPort: 8080
    auth:
      token:
        secretRef: {name: suite-token, namespace: sandbox-system}
        keyName: token
      mtls:
        secretRef: {name: suite-certs, namespace: sandbox-system}
  timeout: 30s
`)
	path := filepath.Join(t.TempDir(), "callout.yaml")
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	strategy := &fakeStrategy{secrets: map[string]map[string][]byte{
		"sandbox-system/suite-token": {"token": []byte("bearer-123")},
		"sandbox-system/suite-certs": {"ca.crt": ca.certPEM, "client.crt": certPEM, "client.key": keyPEM},
	}}
	reg, err := Load(path, 8, time.Minute, strategy)
	require.NoError(t, err)
	adapter, ok := reg.Lookup(DefaultAdapterName)
	require.True(t, ok)
	assert.Equal(t, "sandbox-system", adapter.Service.Namespace)
	assert.Equal(t, "external-sandbox-webhook", adapter.Service.Name)
	assert.Equal(t, "/api/v1/notify", adapter.Service.Path)
	assert.Equal(t, int32(8080), adapter.Service.TargetPort)
	assert.Equal(t, "external-sandbox-webhook.sandbox-system.svc", adapter.ServerName)
	assert.Equal(t, "bearer-123", adapter.Token)
	require.NotNil(t, adapter.ClientCert)

	t.Run("missing service identity fails", func(t *testing.T) {
		cfg := `adapters:
- name: securitygroup
  provider: SelfHostedService
  selfHostedService:
    service: {namespace: sandbox-system}
`
		p := filepath.Join(t.TempDir(), "callout.yaml")
		require.NoError(t, os.WriteFile(p, []byte(cfg), 0o600))
		_, err := Load(p, 8, time.Minute, strategy)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "service.name and namespace are required")
	})

	t.Run("invalid scheme fails", func(t *testing.T) {
		cfg := `adapters:
- name: securitygroup
  provider: SelfHostedService
  selfHostedService:
    service: {namespace: sandbox-system, name: external-sandbox-webhook, path: /api/v1/notify, targetPort: 8443, scheme: ftp}
`
		p := filepath.Join(t.TempDir(), "callout.yaml")
		require.NoError(t, os.WriteFile(p, []byte(cfg), 0o600))
		_, err := Load(p, 8, time.Minute, strategy)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "scheme")
	})

	t.Run("http scheme without bearer token fails", func(t *testing.T) {
		cfg := `adapters:
- name: securitygroup
  provider: SelfHostedService
  selfHostedService:
    service: {namespace: sandbox-system, name: external-sandbox-webhook, path: /api/v1/notify, targetPort: 8443, scheme: http}
`
		p := filepath.Join(t.TempDir(), "callout.yaml")
		require.NoError(t, os.WriteFile(p, []byte(cfg), 0o600))
		_, err := Load(p, 8, time.Minute, strategy)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires auth.token")
	})

	t.Run("plain http endpoint is rejected", func(t *testing.T) {
		cfg := `adapters:
- name: securitygroup
  endpoint: http://10.0.0.1:8080/api/v1/notify
`
		p := filepath.Join(t.TempDir(), "callout.yaml")
		require.NoError(t, os.WriteFile(p, []byte(cfg), 0o600))
		_, err := Load(p, 8, time.Minute, strategy)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a valid https URL")
	})
}

func TestAdapterConfigTokenOnly(t *testing.T) {
	config := `adapters:
- name: securitygroup
  provider: SelfHostedService
  selfHostedService:
    service: {namespace: sandbox-system, name: external-sandbox-webhook, path: /api/v1/notify, targetPort: 8443}
    auth:
      token:
        secretRef: {name: suite-token, namespace: sandbox-system}
`
	path := filepath.Join(t.TempDir(), "callout.yaml")
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	strategy := &fakeStrategy{secrets: map[string]map[string][]byte{
		"sandbox-system/suite-token": {"token": []byte("plain-bearer")},
	}}
	reg, err := Load(path, 8, time.Minute, strategy)
	require.NoError(t, err)
	adapter, ok := reg.Lookup(DefaultAdapterName)
	require.True(t, ok)
	assert.Equal(t, "plain-bearer", adapter.Token, "keyName defaults to token")
	assert.Nil(t, adapter.ClientCert)

	t.Run("custom keyName", func(t *testing.T) {
		cfg := `adapters:
- name: securitygroup
  provider: SelfHostedService
  selfHostedService:
    service: {namespace: sandbox-system, name: external-sandbox-webhook, path: /api/v1/notify, targetPort: 8443}
    auth:
      token:
        secretRef: {name: suite-token, namespace: sandbox-system}
        keyName: access-token
`
		p := filepath.Join(t.TempDir(), "callout.yaml")
		require.NoError(t, os.WriteFile(p, []byte(cfg), 0o600))
		sp := &fakeStrategy{secrets: map[string]map[string][]byte{
			"sandbox-system/suite-token": {"token": []byte("plain-bearer"), "access-token": []byte("named-bearer")},
		}}
		g, err := Load(p, 8, time.Minute, sp)
		require.NoError(t, err)
		got, ok := g.Lookup(DefaultAdapterName)
		require.True(t, ok)
		assert.Equal(t, "named-bearer", got.Token)
	})

	t.Run("missing key fails", func(t *testing.T) {
		cfg := `adapters:
- name: securitygroup
  provider: SelfHostedService
  selfHostedService:
    service: {namespace: sandbox-system, name: external-sandbox-webhook, path: /api/v1/notify, targetPort: 8443}
    auth:
      token:
        secretRef: {name: suite-token, namespace: sandbox-system}
        keyName: absent
`
		p := filepath.Join(t.TempDir(), "callout.yaml")
		require.NoError(t, os.WriteFile(p, []byte(cfg), 0o600))
		sp := &fakeStrategy{secrets: map[string]map[string][]byte{
			"sandbox-system/suite-token": {"token": []byte("plain-bearer")},
		}}
		_, err := Load(p, 8, time.Minute, sp)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `has no key "absent"`)
	})

	t.Run("caSecretRef pins the server without client certs", func(t *testing.T) {
		ca := newTestCA(t)
		cfg := `adapters:
- name: securitygroup
  provider: SelfHostedService
  selfHostedService:
    service: {namespace: sandbox-system, name: external-sandbox-webhook, path: /api/v1/notify, targetPort: 8443}
    caSecretRef: {name: suite-ca, namespace: sandbox-system}
    auth:
      token:
        secretRef: {name: suite-token, namespace: sandbox-system}
`
		p := filepath.Join(t.TempDir(), "callout.yaml")
		require.NoError(t, os.WriteFile(p, []byte(cfg), 0o600))
		sp := &fakeStrategy{secrets: map[string]map[string][]byte{
			"sandbox-system/suite-token": {"token": []byte("plain-bearer")},
			"sandbox-system/suite-ca":    {"ca.crt": ca.certPEM},
		}}
		reg, err := Load(p, 8, time.Minute, sp)
		require.NoError(t, err)
		adapter, ok := reg.Lookup(DefaultAdapterName)
		require.True(t, ok)
		assert.Equal(t, "plain-bearer", adapter.Token)
		assert.Equal(t, ca.certPEM, adapter.CACertPEM)
		assert.Nil(t, adapter.ClientCert)

		t.Run("CA secret missing ca.crt fails", func(t *testing.T) {
			cfg := `adapters:
- name: securitygroup
  provider: SelfHostedService
  selfHostedService:
    service: {namespace: sandbox-system, name: external-sandbox-webhook, path: /api/v1/notify, targetPort: 8443}
    caSecretRef: {name: suite-ca, namespace: sandbox-system}
`
			p := filepath.Join(t.TempDir(), "callout.yaml")
			require.NoError(t, os.WriteFile(p, []byte(cfg), 0o600))
			empty := &fakeStrategy{secrets: map[string]map[string][]byte{
				"sandbox-system/suite-ca": {"other": []byte("not-a-ca")},
			}}
			_, err := Load(p, 8, time.Minute, empty)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "CA secret must contain ca.crt")
		})
	})
}
