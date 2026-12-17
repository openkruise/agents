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
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		cfg     string
		secrets map[string]map[string][]byte
		wantErr string
	}{
		{
			name:    "missing endpoint",
			cfg:     "adapters:\n- name: suite\n",
			wantErr: "endpoint is required",
		},
		{
			name:    "unreadable caFile",
			cfg:     "adapters:\n- name: suite\n  endpoint: https://a.example.com/api\n  caFile: /nonexistent/ca.crt\n",
			wantErr: "failed to read CA file",
		},
		{
			name:    "certFile without keyFile",
			cfg:     "adapters:\n- name: suite\n  endpoint: https://a.example.com/api\n  certFile: /tmp/c.crt\n",
			wantErr: "certFile and keyFile must be provided together",
		},
		{
			name:    "unloadable client keypair",
			cfg:     "adapters:\n- name: suite\n  endpoint: https://a.example.com/api\n  certFile: /nonexistent/c.crt\n  keyFile: /nonexistent/c.key\n",
			wantErr: "failed to load client certificate and key",
		},
		{
			name:    "invalid adapter timeout",
			cfg:     "adapters:\n- name: suite\n  endpoint: https://a.example.com/api\n  timeout: notaduration\n",
			wantErr: "invalid timeout",
		},
		{
			name:    "selfHostedService provider without block",
			cfg:     "adapters:\n- name: suite\n  provider: SelfHostedService\n",
			wantErr: "selfHostedService is required",
		},
		{
			name:    "selfHostedService missing targetPort",
			cfg:     "adapters:\n- name: suite\n  provider: SelfHostedService\n  selfHostedService:\n    service: {namespace: ns, name: svc}\n",
			wantErr: "targetPort must be positive",
		},
		{
			name:    "selfHostedService unreadable caFile",
			cfg:     "adapters:\n- name: suite\n  provider: SelfHostedService\n  selfHostedService:\n    service: {namespace: ns, name: svc, targetPort: 443}\n    caFile: /nonexistent/ca.crt\n",
			wantErr: "failed to read CA file",
		},
		{
			name:    "selfHostedService invalid timeout",
			cfg:     "adapters:\n- name: suite\n  timeout: bad\n  provider: SelfHostedService\n  selfHostedService:\n    service: {namespace: ns, name: svc, targetPort: 443}\n",
			wantErr: "invalid timeout",
		},
		{
			name: "mTLS secret without client cert",
			cfg: "adapters:\n- name: suite\n  provider: SelfHostedService\n  selfHostedService:\n    service: {namespace: ns, name: svc, targetPort: 443}\n" +
				"    auth:\n      mtls:\n        secretRef: {namespace: ns, name: certs}\n",
			secrets: map[string]map[string][]byte{"ns/certs": {"ca.crt": []byte("ca")}},
			wantErr: "mTLS secret must contain client.crt and client.key",
		},
		{
			name: "mTLS secret with unparsable keypair",
			cfg: "adapters:\n- name: suite\n  provider: SelfHostedService\n  selfHostedService:\n    service: {namespace: ns, name: svc, targetPort: 443}\n" +
				"    auth:\n      mtls:\n        secretRef: {namespace: ns, name: certs}\n",
			secrets: map[string]map[string][]byte{"ns/certs": {"client.crt": []byte("junk"), "client.key": []byte("junk")}},
			wantErr: "failed to parse client certificate and key",
		},
		{
			name: "token secret missing key",
			cfg: "adapters:\n- name: suite\n  provider: SelfHostedService\n  selfHostedService:\n    service: {namespace: ns, name: svc, targetPort: 443}\n" +
				"    auth:\n      token:\n        secretRef: {namespace: ns, name: tok}\n",
			secrets: map[string]map[string][]byte{"ns/tok": {"other": []byte("x")}},
			wantErr: "has no key",
		},
		{
			name: "caSecretRef without ca.crt",
			cfg: "adapters:\n- name: suite\n  provider: SelfHostedService\n  selfHostedService:\n    service: {namespace: ns, name: svc, targetPort: 443}\n" +
				"    caSecretRef: {namespace: ns, name: ca}\n",
			secrets: map[string]map[string][]byte{"ns/ca": {"other": []byte("x")}},
			wantErr: "CA secret must contain ca.crt",
		},
		{
			name:    "dynamicConfig missing namespace",
			cfg:     "dynamicConfig:\n  configMapRef:\n    name: reg\n    key: adapters.yaml\n",
			wantErr: "configMapRef.name and namespace are required",
		},
		{
			name:    "dynamicConfig missing key",
			cfg:     "dynamicConfig:\n  configMapRef:\n    namespace: ns\n    name: reg\n",
			wantErr: "configMapRef.key is required",
		},
		{
			name:    "dynamicConfig invalid defaults timeout",
			cfg:     "dynamicConfig:\n  configMapRef: {namespace: ns, name: reg, key: adapters.yaml}\ndefaults:\n  timeout: bogus\n",
			wantErr: "defaults.timeout",
		},
		{
			name:    "duplicate adapter names",
			cfg:     "adapters:\n- name: suite\n  endpoint: https://a.example.com/api\n- name: suite\n  endpoint: https://b.example.com/api\n",
			wantErr: "duplicate callout adapter name",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "callout.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tt.cfg), 0o600))
			_, err := Load(path, 2, time.Minute, &fakeStrategy{secrets: tt.secrets})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestSelfHostedServiceDefaultPath(t *testing.T) {
	cfg := "adapters:\n- name: default\n  provider: SelfHostedService\n  selfHostedService:\n" +
		"    service: {namespace: ns, name: svc, targetPort: 443}\n" +
		"    auth:\n      token:\n        secretRef: {namespace: ns, name: tok}\n"
	path := filepath.Join(t.TempDir(), "callout.yaml")
	require.NoError(t, os.WriteFile(path, []byte(cfg), 0o600))
	reg, err := Load(path, 2, time.Minute, &fakeStrategy{secrets: map[string]map[string][]byte{
		"ns/tok": {"token": []byte("t")},
	}})
	require.NoError(t, err)
	adapter, ok := reg.Lookup(DefaultAdapterName)
	require.True(t, ok)
	assert.Equal(t, "/api/v1/notify", adapter.Service.Path)
}

func TestNewRegistryValidation(t *testing.T) {
	valid := Adapter{Name: "suite", Endpoint: "https://a.example.com/api"}
	tests := []struct {
		name    string
		adapter Adapter
		wantErr string
	}{
		{name: "empty name", adapter: Adapter{Endpoint: valid.Endpoint}, wantErr: "adapter name is required"},
		{name: "bad endpoint", adapter: Adapter{Name: "suite", Endpoint: "not-a-url"}, wantErr: "not a valid https URL"},
		{
			name: "invalid service scheme",
			adapter: Adapter{Name: "suite", Token: "t", Service: &ServiceRef{
				Namespace: "ns", Name: "svc", TargetPort: 443, Scheme: "ftp",
			}},
			wantErr: "service scheme",
		},
		{
			name: "http service without token",
			adapter: Adapter{Name: "suite", Service: &ServiceRef{
				Namespace: "ns", Name: "svc", TargetPort: 80, Scheme: "http",
			}},
			wantErr: "requires a bearer token",
		},
		{
			name:    "unparsable CA PEM",
			adapter: Adapter{Name: "suite", Endpoint: valid.Endpoint, CACertPEM: []byte("junk")},
			wantErr: "CA PEM contains no parseable certificates",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewRegistry([]Adapter{tt.adapter}, 1, time.Second, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestRegistryAccessors(t *testing.T) {
	var nilReg *Registry
	assert.Zero(t, nilReg.Len())
	assert.False(t, nilReg.HasAdapter("suite"))
	_, _, _, ok := nilReg.DynamicSource()
	assert.False(t, ok)

	reg, err := NewRegistry([]Adapter{{Name: "suite", Endpoint: "https://a.example.com/api"}}, 1, time.Second, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, reg.Len())
	assert.True(t, reg.HasAdapter("suite"))
	assert.False(t, reg.HasAdapter("ghost"))
	_, _, _, ok = reg.DynamicSource()
	assert.False(t, ok)

	dynReg, err := LoadConfig(Config{
		DynamicConfig: &DynamicConfigConfig{ConfigMapRef: ConfigMapRef{Namespace: "ns", Name: "reg", Key: "adapters.yaml"}},
	}, 1, time.Second, &fakeStrategy{})
	require.NoError(t, err)
	assert.True(t, dynReg.HasAdapter("anything"), "dynamic source may resolve the name at invocation time")
	ns, name, key, ok := dynReg.DynamicSource()
	require.True(t, ok)
	assert.Equal(t, "ns/reg:adapters.yaml", ns+"/"+name+":"+key)
}

func TestParseConfigMapRef(t *testing.T) {
	ref, err := ParseConfigMapRef("tenant-ns/callout-adapters:adapters.yaml")
	require.NoError(t, err)
	assert.Equal(t, "tenant-ns", ref.Namespace)
	assert.Equal(t, "callout-adapters", ref.Name)
	assert.Equal(t, "adapters.yaml", ref.Key)

	for _, bad := range []string{"", "no-colon", "ns/name", ":key", "ns/", "ns/name:"} {
		_, err := ParseConfigMapRef(bad)
		assert.Error(t, err, "input %q must be rejected", bad)
	}
}

func TestInvokeTransportFailure(t *testing.T) {
	reg, err := NewRegistry([]Adapter{{
		Name:     "suite",
		Endpoint: "https://127.0.0.1:1/api/v1/notify",
		Timeout:  500 * time.Millisecond,
	}}, 1, time.Second, nil)
	require.NoError(t, err)
	err = reg.Invoke(t.Context(), "suite", Request{Name: "sbx"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "request failed")
}

type resolveErrStrategy struct {
	fakeStrategy
	err error
}

func (s *resolveErrStrategy) ResolveEndpoints(context.Context, string, string) ([]string, error) {
	return nil, s.err
}

func TestInvokeServiceErrors(t *testing.T) {
	service := &ServiceRef{Namespace: "ns", Name: "svc", Path: "/api/v1/notify", TargetPort: 443}

	t.Run("no resolution strategy", func(t *testing.T) {
		reg, err := NewRegistry([]Adapter{{Name: "suite", Token: "t", Service: service}}, 1, time.Second, nil)
		require.NoError(t, err)
		err = reg.Invoke(t.Context(), "suite", Request{Name: "sbx"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no endpoint resolution strategy")
	})

	t.Run("resolution error surfaces", func(t *testing.T) {
		strategy := &resolveErrStrategy{err: errors.New("boom")}
		reg, err := NewRegistry([]Adapter{{Name: "suite", Token: "t", Service: service}}, 1, time.Second, strategy)
		require.NoError(t, err)
		err = reg.Invoke(t.Context(), "suite", Request{Name: "sbx"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "resolve endpoints")
	})

	t.Run("no ready endpoints", func(t *testing.T) {
		reg, err := NewRegistry([]Adapter{{Name: "suite", Token: "t", Service: service}}, 1, time.Second, &fakeStrategy{})
		require.NoError(t, err)
		err = reg.Invoke(t.Context(), "suite", Request{Name: "sbx"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "has no ready endpoints")
	})
}

func TestDynamicAdapterErrors(t *testing.T) {
	newDynamic := func(t *testing.T, content string, strategy Strategy) *Registry {
		t.Helper()
		reg, err := LoadConfig(Config{
			DynamicConfig: &DynamicConfigConfig{ConfigMapRef: ConfigMapRef{Namespace: "ns", Name: "reg", Key: "adapters.yaml"}},
		}, 1, time.Second, strategy)
		require.NoError(t, err)
		return reg
	}

	t.Run("malformed yaml", func(t *testing.T) {
		reg := newDynamic(t, "", &fakeStrategy{configMaps: map[string]map[string]string{
			"ns/reg": {"adapters.yaml": "adapters: [unclosed"},
		}})
		err := reg.Invoke(t.Context(), "suite", Request{Name: "sbx"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "malformed")
	})

	t.Run("invalid adapter entry", func(t *testing.T) {
		reg := newDynamic(t, "", &fakeStrategy{configMaps: map[string]map[string]string{
			"ns/reg": {"adapters.yaml": "adapters:\n- name: suite\n  provider: SelfHostedService\n"},
		}})
		err := reg.Invoke(t.Context(), "suite", Request{Name: "sbx"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid")
	})

	t.Run("missing config strategy", func(t *testing.T) {
		reg := newDynamic(t, "", nil)
		err := reg.Invoke(t.Context(), "suite", Request{Name: "sbx"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no config strategy for dynamic adapters")
	})
}

func TestInvokeResponseSummaries(t *testing.T) {
	ca := newTestCA(t)

	t.Run("empty body is summarized", func(t *testing.T) {
		srv := newPlainTLSServer(t, ca, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		})
		reg := testRegistry(t, ca, srv, 1, time.Second)
		err := reg.Invoke(t.Context(), "test-adapter", Request{Name: "sbx"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "(empty body)")
	})

	t.Run("long body is truncated", func(t *testing.T) {
		long := strings.Repeat("x", 400)
		srv := newPlainTLSServer(t, ca, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(long))
		})
		reg := testRegistry(t, ca, srv, 1, time.Second)
		err := reg.Invoke(t.Context(), "test-adapter", Request{Name: "sbx"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "...")
		assert.NotContains(t, err.Error(), long)
	})
}

// Keep httptest imported for parity with the sibling test files.
var _ = httptest.NewServer
