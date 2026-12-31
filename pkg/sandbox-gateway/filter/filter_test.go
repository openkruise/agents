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

package filter

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/envoyproxy/envoy/contrib/golang/common/go/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/identity/oidc"
	"github.com/openkruise/agents/pkg/sandbox-gateway/registry"
	serving "github.com/openkruise/agents/pkg/sandbox-gateway/sessionservice"
	"github.com/openkruise/agents/pkg/sandbox-gateway/wake"
	"github.com/openkruise/agents/pkg/sandboxroute"
	crroute "github.com/openkruise/agents/pkg/sandboxroute/projection"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/utils/expectations"
)

type fakeJWTVerifier struct {
	claims *oidc.TrafficAccessTokenClaims
	err    error
	rawJWT string
}

func (v *fakeJWTVerifier) Verify(rawJWT string) (*oidc.TrafficAccessTokenClaims, error) {
	v.rawJWT = rawJWT
	return v.claims, v.err
}

func putTestRoute(t *testing.T, routeRegistry *registry.Registry, id string, route sandboxroute.Route) {
	t.Helper()
	activateTestRegistry(routeRegistry)
	route.ID = id
	if route.Namespace == "" {
		route.Namespace = "test"
	}
	if route.Name == "" {
		route.Name = id
	}
	if route.UID == "" {
		route.UID = types.UID("test-" + id)
	}
	if route.ResourceVersion == "" {
		route.ResourceVersion = "1"
	}
	result := routeRegistry.Upsert(route)
	require.Equal(t, sandboxroute.EventResultApplied, result.Result)
}

func activateTestRegistry(routeRegistry *registry.Registry) {
	routeRegistry.SetReady(true)
}

// useTestRegistry points registry.GetRegistry at an isolated Registry for the
// duration of the test and returns it, restoring the original getter on cleanup.
// Tests using it must not call t.Parallel, since GetRegistry is a shared
// package-level variable.
func useTestRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	r := registry.NewRegistry()
	orig := registry.GetRegistry
	registry.GetRegistry = func() *registry.Registry { return r }
	t.Cleanup(func() { registry.GetRegistry = orig })
	return r
}

// mockRequestHeaderMap implements api.RequestHeaderMap for testing
type mockRequestHeaderMap struct {
	headers    map[string]string
	additional [][2]string
	inRange    bool
}

func newMockRequestHeaderMap() *mockRequestHeaderMap {
	return &mockRequestHeaderMap{headers: make(map[string]string)}
}

func (m *mockRequestHeaderMap) Get(key string) (string, bool) {
	if m.inRange {
		panic("Get during Range")
	}
	val, ok := m.headers[key]
	return val, ok
}

func (m *mockRequestHeaderMap) GetRaw(name string) string {
	val, _ := m.headers[name]
	return val
}

func (m *mockRequestHeaderMap) Values(key string) []string {
	var values []string
	for name, value := range m.headers {
		if strings.EqualFold(name, key) {
			values = append(values, value)
		}
	}
	for _, kv := range m.additional {
		if strings.EqualFold(kv[0], key) {
			values = append(values, kv[1])
		}
	}
	return values
}

func (m *mockRequestHeaderMap) Set(key, value string) {
	if m.inRange {
		panic("Set during Range")
	}
	m.headers[key] = value
}

func (m *mockRequestHeaderMap) Add(key, value string) {
	if _, ok := m.headers[key]; ok {
		m.additional = append(m.additional, [2]string{key, value})
		return
	}
	m.headers[key] = value
}

func (m *mockRequestHeaderMap) Del(key string) {
	if m.inRange {
		panic("Del during Range")
	}
	for name := range m.headers {
		if strings.EqualFold(name, key) {
			delete(m.headers, name)
		}
	}
	kept := m.additional[:0]
	for _, kv := range m.additional {
		if !strings.EqualFold(kv[0], key) {
			kept = append(kept, kv)
		}
	}
	m.additional = kept
}

func (m *mockRequestHeaderMap) Range(f func(key, value string) bool) {
	m.inRange = true
	defer func() { m.inRange = false }()
	for _, kv := range m.additional {
		if !f(kv[0], kv[1]) {
			return
		}
	}
	// Include pseudo-headers that a real Envoy filter would provide
	if !f(":scheme", m.Scheme()) {
		return
	}
	if !f(":authority", m.Host()) {
		return
	}
	if !f(":path", m.Path()) {
		return
	}
	for k, v := range m.headers {
		if !f(k, v) {
			break
		}
	}
}

func (m *mockRequestHeaderMap) RangeWithCopy(f func(key, value string) bool) {
	for k, v := range m.headers {
		if !f(k, v) {
			break
		}
	}
}

func (m *mockRequestHeaderMap) GetAllHeaders() map[string][]string {
	result := make(map[string][]string)
	for k, v := range m.headers {
		result[k] = []string{v}
	}
	for _, kv := range m.additional {
		result[kv[0]] = append(result[kv[0]], kv[1])
	}
	return result
}

func (m *mockRequestHeaderMap) Scheme() string          { return "http" }
func (m *mockRequestHeaderMap) Host() string            { return "localhost" }
func (m *mockRequestHeaderMap) Path() string            { return "/" }
func (m *mockRequestHeaderMap) SetMethod(method string) { m.Set(":method", method) }
func (m *mockRequestHeaderMap) SetHost(string)          {}
func (m *mockRequestHeaderMap) SetPath(string)          {}

func (m *mockRequestHeaderMap) Method() string {
	if method, ok := m.headers[":method"]; ok {
		return method
	}
	return http.MethodGet
}

// mockRequestHeaderMapWithHost extends mockRequestHeaderMap to allow custom Host() value
type mockRequestHeaderMapWithHost struct {
	mockRequestHeaderMap
	hostValue string
}

func (m *mockRequestHeaderMapWithHost) Host() string {
	return m.hostValue
}

func (m *mockRequestHeaderMapWithHost) Range(f func(key, value string) bool) {
	m.inRange = true
	defer func() { m.inRange = false }()
	for _, kv := range m.additional {
		if !f(kv[0], kv[1]) {
			return
		}
	}
	if !f(":scheme", m.Scheme()) {
		return
	}
	if !f(":authority", m.hostValue) {
		return
	}
	if !f(":path", m.Path()) {
		return
	}
	for k, v := range m.headers {
		if !f(k, v) {
			break
		}
	}
}

// mockRequestHeaderMapCustom extends mockRequestHeaderMap to allow custom Host(), Path(), and Scheme() values
type mockRequestHeaderMapCustom struct {
	mockRequestHeaderMap
	hostValue   string
	pathValue   string
	schemeValue string
}

func (m *mockRequestHeaderMapCustom) Host() string {
	if m.hostValue != "" {
		return m.hostValue
	}
	return "localhost"
}

func (m *mockRequestHeaderMapCustom) Path() string {
	if path, ok := m.headers[":path"]; ok {
		return path
	}
	if m.pathValue != "" {
		return m.pathValue
	}
	return "/"
}

func (m *mockRequestHeaderMapCustom) Scheme() string {
	if m.schemeValue != "" {
		return m.schemeValue
	}
	return "http"
}

func (m *mockRequestHeaderMapCustom) Range(f func(key, value string) bool) {
	m.inRange = true
	defer func() { m.inRange = false }()
	for _, kv := range m.additional {
		if !f(kv[0], kv[1]) {
			return
		}
	}
	if !f(":scheme", m.Scheme()) {
		return
	}
	if !f(":authority", m.Host()) {
		return
	}
	if !f(":path", m.Path()) {
		return
	}
	for k, v := range m.headers {
		if !f(k, v) {
			break
		}
	}
}

// defaultTestAdapter creates an E2BAdapter matching the default filter config
func defaultTestAdapter() *adapters.E2BAdapter {
	return adapters.NewE2BAdapterWithOptions(0, adapters.E2BAdapterOptions{
		SandboxIDHeader:   DefaultSandboxHeaderName,
		SandboxPortHeader: DefaultSandboxPortHeader,
		HostHeader:        DefaultHostHeaderName,
		DefaultPort:       49983,
	})
}

// putRunningTestRoute registers a Running route with the given IP; use
// putTestRoute directly when the test needs a non-Running state.
func putRunningTestRoute(t *testing.T, routeRegistry *registry.Registry, id, ip string) {
	t.Helper()
	putTestRoute(t, routeRegistry, id, sandboxroute.Route{
		IP:              ip,
		State:           sandboxstate.Running,
		ResourceVersion: "1",
	})
}

// newTestFilterWithDeps builds a sandboxFilter with explicit adapter and JWT
// manager dependencies alongside its mock callbacks.
func newTestFilterWithDeps(cfg *Config, adapter *adapters.E2BAdapter, jwtManager JWTAuthManager) (*sandboxFilter, *mockFilterCallbackHandler) {
	callbacks := newMockFilterCallbackHandler()
	return &sandboxFilter{
		callbacks:      callbacks,
		config:         cfg,
		adapter:        adapter,
		jwtAuthManager: jwtManager,
	}, callbacks
}

// newTestFilter builds a sandboxFilter from cfg with the default path-based
// adapter and returns it alongside its mock callbacks, covering the common
// per-test setup.
func newTestFilter(cfg *Config) (*sandboxFilter, *mockFilterCallbackHandler) {
	return newTestFilterWithDeps(cfg, defaultTestAdapter(), nil)
}

// newSandboxHeader returns a request header map carrying the sandbox ID header.
func newSandboxHeader(sandboxID string) *mockRequestHeaderMap {
	header := newMockRequestHeaderMap()
	header.Set(DefaultSandboxHeaderName, sandboxID)
	return header
}

// newHostHeader returns a request header map whose Host is the given value.
func newHostHeader(host string) *mockRequestHeaderMapWithHost {
	return &mockRequestHeaderMapWithHost{
		mockRequestHeaderMap: *newMockRequestHeaderMap(),
		hostValue:            host,
	}
}

// newKruisePathHeader returns a request header map whose :path uses the kruise
// custom protocol.
func newKruisePathHeader(path string) *mockRequestHeaderMapCustom {
	return &mockRequestHeaderMapCustom{
		mockRequestHeaderMap: *newMockRequestHeaderMap(),
		pathValue:            path,
	}
}

// mockDynamicMetadata implements api.DynamicMetadata for testing
type mockDynamicMetadata struct {
	data map[string]map[string]interface{}
}

func newMockDynamicMetadata() *mockDynamicMetadata {
	return &mockDynamicMetadata{data: make(map[string]map[string]interface{})}
}

func (m *mockDynamicMetadata) Get(filterName string) map[string]interface{} {
	return m.data[filterName]
}

func (m *mockDynamicMetadata) Set(filterName string, key string, value interface{}) {
	if m.data[filterName] == nil {
		m.data[filterName] = make(map[string]interface{})
	}
	m.data[filterName][key] = value
}

// mockStreamInfo implements api.StreamInfo for testing
type mockStreamInfo struct {
	dynamicMetadata *mockDynamicMetadata
}

func newMockStreamInfo() *mockStreamInfo {
	return &mockStreamInfo{dynamicMetadata: newMockDynamicMetadata()}
}

func (m *mockStreamInfo) DynamicMetadata() api.DynamicMetadata {
	return m.dynamicMetadata
}

func (m *mockStreamInfo) GetRouteName() string                  { return "" }
func (m *mockStreamInfo) FilterChainName() string               { return "" }
func (m *mockStreamInfo) Protocol() (string, bool)              { return "", false }
func (m *mockStreamInfo) ResponseCode() (uint32, bool)          { return 0, false }
func (m *mockStreamInfo) ResponseCodeDetails() (string, bool)   { return "", false }
func (m *mockStreamInfo) AttemptCount() uint32                  { return 0 }
func (m *mockStreamInfo) DownstreamLocalAddress() string        { return "" }
func (m *mockStreamInfo) DownstreamRemoteAddress() string       { return "" }
func (m *mockStreamInfo) UpstreamLocalAddress() (string, bool)  { return "", false }
func (m *mockStreamInfo) UpstreamRemoteAddress() (string, bool) { return "", false }
func (m *mockStreamInfo) UpstreamClusterName() (string, bool)   { return "", false }
func (m *mockStreamInfo) FilterState() api.FilterState          { return nil }
func (m *mockStreamInfo) VirtualClusterName() (string, bool)    { return "", false }
func (m *mockStreamInfo) WorkerID() uint32                      { return 0 }

// mockDecoderFilterCallbacks implements api.DecoderFilterCallbacks for testing
type mockDecoderFilterCallbacks struct {
	sendLocalReplyCalled bool
	replyStatusCode      int
	replyBody            string
	replyDetails         string
	replyHeaders         map[string][]string

	continueCalled   bool
	continueStatus   api.StatusType
	addedData        []byte
	addDataStreaming []bool

	// done is signalled when Continue or SendLocalReply is called,
	// allowing tests to synchronize with async wake goroutines.
	done chan struct{}
}

func (m *mockDecoderFilterCallbacks) Continue(statusType api.StatusType) {
	m.continueCalled = true
	m.continueStatus = statusType
	if m.done != nil {
		select {
		case m.done <- struct{}{}:
		default:
		}
	}
}

func (m *mockDecoderFilterCallbacks) SendLocalReply(responseCode int, bodyText string, headers map[string][]string, grpcStatus int64, details string) {
	m.sendLocalReplyCalled = true
	m.replyStatusCode = responseCode
	m.replyBody = bodyText
	m.replyDetails = details
	m.replyHeaders = make(map[string][]string, len(headers))
	for key, values := range headers {
		m.replyHeaders[key] = append([]string(nil), values...)
	}
	if m.done != nil {
		select {
		case m.done <- struct{}{}:
		default:
		}
	}
}

func (m *mockDecoderFilterCallbacks) RecoverPanic() {}

func (m *mockDecoderFilterCallbacks) AddData(data []byte, isStreaming bool) {
	m.addedData = append(m.addedData, data...)
	m.addDataStreaming = append(m.addDataStreaming, isStreaming)
}

func (m *mockDecoderFilterCallbacks) InjectData(data []byte) {}

func (m *mockDecoderFilterCallbacks) SetUpstreamOverrideHost(host string, strict bool) error {
	return nil
}

// mockFilterCallbackHandler implements api.FilterCallbackHandler for testing
type mockFilterCallbackHandler struct {
	streamInfo       *mockStreamInfo
	decoderCallbacks *mockDecoderFilterCallbacks
	clearRouteCalls  int
}

func newMockFilterCallbackHandler() *mockFilterCallbackHandler {
	return &mockFilterCallbackHandler{
		streamInfo:       newMockStreamInfo(),
		decoderCallbacks: &mockDecoderFilterCallbacks{},
	}
}

func (m *mockFilterCallbackHandler) StreamInfo() api.StreamInfo {
	return m.streamInfo
}

func (m *mockFilterCallbackHandler) ClearRouteCache() { m.clearRouteCalls++ }

func (m *mockFilterCallbackHandler) RefreshRouteCache() {}

func (m *mockFilterCallbackHandler) Log(level api.LogType, msg string) {}

func (m *mockFilterCallbackHandler) LogLevel() api.LogType { return api.Info }

func (m *mockFilterCallbackHandler) GetProperty(key string) (string, error) {
	return "", nil
}

func (m *mockFilterCallbackHandler) SecretManager() api.SecretManager { return nil }

func (m *mockFilterCallbackHandler) DecoderFilterCallbacks() api.DecoderFilterCallbacks {
	return m.decoderCallbacks
}

func (m *mockFilterCallbackHandler) EncoderFilterCallbacks() api.EncoderFilterCallbacks {
	return nil
}

// TestDecodeHeadersExtractionVectors covers every routable ID/port extraction
// vector: the matrix of parsing itself is authoritative in the adapters package.
func TestDecodeHeadersExtractionVectors(t *testing.T) {
	tests := []struct {
		name      string
		routes    map[string]string // route ID -> upstream IP
		request   func() api.RequestHeaderMap
		endStream bool
		wantHost  string
		wantPath  string
	}{
		{
			name: "sandbox header beats host header",
			routes: map[string]string{
				"default--sandbox-header": "10.0.0.1",
				"default--host-header":    "10.0.0.2",
			},
			request: func() api.RequestHeaderMap {
				header := newHostHeader("8080-default--host-header.example.com")
				header.Set(DefaultSandboxHeaderName, "default--sandbox-header")
				header.Set(DefaultSandboxPortHeader, "9090")
				return header
			},
			endStream: true,
			wantHost:  "10.0.0.1:9090",
		},
		{
			name:   "host header fallback carries the port",
			routes: map[string]string{"default--host-sandbox": "10.0.0.2"},
			request: func() api.RequestHeaderMap {
				return newHostHeader("8080-default--host-sandbox.example.com")
			},
			endStream: true,
			wantHost:  "10.0.0.2:8080",
		},
		{
			name:   "sandbox header uses the default port",
			routes: map[string]string{"default--running-sandbox": "10.0.0.5"},
			request: func() api.RequestHeaderMap {
				return newSandboxHeader("default--running-sandbox")
			},
			endStream: true,
			wantHost:  "10.0.0.5:49983",
		},
		{
			name:   "port header overrides the default port",
			routes: map[string]string{"default--port-sandbox": "10.0.0.6"},
			request: func() api.RequestHeaderMap {
				header := newSandboxHeader("default--port-sandbox")
				header.Set(DefaultSandboxPortHeader, "8080")
				return header
			},
			endStream: true,
			wantHost:  "10.0.0.6:8080",
		},
		{
			name:   "highest valid port is accepted",
			routes: map[string]string{"default--port-sandbox": "10.0.0.6"},
			request: func() api.RequestHeaderMap {
				header := newSandboxHeader("default--port-sandbox")
				header.Set(DefaultSandboxPortHeader, "65535")
				return header
			},
			endStream: true,
			wantHost:  "10.0.0.6:65535",
		},
		{
			name:   "IPv6 upstream via sandbox header",
			routes: map[string]string{"default--ipv6-sandbox": "2001:db8::1"},
			request: func() api.RequestHeaderMap {
				return newSandboxHeader("default--ipv6-sandbox")
			},
			endStream: true,
			wantHost:  "[2001:db8::1]:49983",
		},
		{
			name:   "IPv6 upstream via host header",
			routes: map[string]string{"default--ipv6-sandbox": "2001:db8::1"},
			request: func() api.RequestHeaderMap {
				return newHostHeader("8080-default--ipv6-sandbox.example.com")
			},
			endStream: true,
			wantHost:  "[2001:db8::1]:8080",
		},
		{
			name:   "kruise custom protocol rewrites the path",
			routes: map[string]string{"ns--mysandbox": "10.0.0.10"},
			request: func() api.RequestHeaderMap {
				return newKruisePathHeader("/kruise/ns--mysandbox/3000/api/v1/data")
			},
			endStream: true,
			wantHost:  "10.0.0.10:3000",
			wantPath:  "/api/v1/data",
		},
		{
			name:   "endStream false behaves identically",
			routes: map[string]string{"default--running-sandbox": "10.0.0.5"},
			request: func() api.RequestHeaderMap {
				return newSandboxHeader("default--running-sandbox")
			},
			wantHost: "10.0.0.5:49983",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := useTestRegistry(t)
			for id, ip := range tt.routes {
				putRunningTestRoute(t, r, id, ip)
			}
			filter, callbacks := newTestFilter(DefaultConfig())
			header := tt.request()

			status := filter.DecodeHeaders(header, tt.endStream)

			assert.Equal(t, api.Continue, status)
			assert.False(t, callbacks.decoderCallbacks.sendLocalReplyCalled)
			metadata := callbacks.streamInfo.dynamicMetadata.data["envoy.lb.original_dst"]
			require.NotNil(t, metadata)
			assert.Equal(t, tt.wantHost, metadata["host"])
			if tt.wantPath != "" {
				path, ok := header.Get(":path")
				assert.True(t, ok)
				assert.Equal(t, tt.wantPath, path)
			}
		})
	}
}

// TestDecodeHeadersLocalReplies covers every local-reply branch: invalid
// ports, missing route, non-running states, and registry readiness gating.
func TestDecodeHeadersLocalReplies(t *testing.T) {
	tests := []struct {
		name         string
		arrange      func(t *testing.T, r *registry.Registry)
		sandboxID    string
		request      func() api.RequestHeaderMap // defaults to the sandbox ID header
		wantCode     int
		wantDetails  string
		wantBodyPart string
	}{
		{
			name: "zero port header is rejected",
			arrange: func(t *testing.T, r *registry.Registry) {
				putRunningTestRoute(t, r, "default--test-sandbox", "10.0.0.1")
			},
			request: func() api.RequestHeaderMap {
				header := newSandboxHeader("default--test-sandbox")
				header.Set(DefaultSandboxPortHeader, "0")
				return header
			},
			wantCode:     400,
			wantDetails:  "invalid_sandbox_port",
			wantBodyPart: "invalid sandbox port: 0",
		},
		{
			name: "negative port header is rejected",
			arrange: func(t *testing.T, r *registry.Registry) {
				putRunningTestRoute(t, r, "default--test-sandbox", "10.0.0.1")
			},
			request: func() api.RequestHeaderMap {
				header := newSandboxHeader("default--test-sandbox")
				header.Set(DefaultSandboxPortHeader, "-1")
				return header
			},
			wantCode:     400,
			wantDetails:  "invalid_sandbox_port",
			wantBodyPart: "invalid sandbox port: -1",
		},
		{
			name: "out-of-range host header port is rejected",
			arrange: func(t *testing.T, r *registry.Registry) {
				putRunningTestRoute(t, r, "default--test-sandbox", "10.0.0.1")
			},
			request: func() api.RequestHeaderMap {
				return newHostHeader("70000-default--test-sandbox.example.com")
			},
			wantCode:     400,
			wantDetails:  "invalid_sandbox_port",
			wantBodyPart: "invalid sandbox port: 70000",
		},
		{
			name: "out-of-range kruise path port is rejected",
			arrange: func(t *testing.T, r *registry.Registry) {
				putRunningTestRoute(t, r, "default--test-sandbox", "10.0.0.1")
			},
			request: func() api.RequestHeaderMap {
				return newKruisePathHeader("/kruise/default--test-sandbox/65536/api")
			},
			wantCode:     400,
			wantDetails:  "invalid_sandbox_port",
			wantBodyPart: "invalid sandbox port: 65536",
		},
		{
			name: "missing sandbox",
			arrange: func(t *testing.T, r *registry.Registry) {
				activateTestRegistry(r)
			},
			sandboxID:    "nonexistent-sandbox",
			wantCode:     502,
			wantDetails:  "sandbox_not_found",
			wantBodyPart: "nonexistent-sandbox",
		},
		{
			name: "creating sandbox is not routable",
			arrange: func(t *testing.T, r *registry.Registry) {
				putTestRoute(t, r, "default--test-sandbox", sandboxroute.Route{
					IP: "10.0.0.1", State: sandboxstate.Creating, ResourceVersion: "1",
				})
			},
			sandboxID:    "default--test-sandbox",
			wantCode:     502,
			wantDetails:  "sandbox_not_running",
			wantBodyPart: "healthy sandbox not found",
		},
		{
			name: "available sandbox is not routable",
			arrange: func(t *testing.T, r *registry.Registry) {
				putTestRoute(t, r, "default--test-sandbox", sandboxroute.Route{
					IP: "10.0.0.1", State: sandboxstate.Available, ResourceVersion: "1",
				})
			},
			sandboxID:    "default--test-sandbox",
			wantCode:     502,
			wantDetails:  "sandbox_not_running",
			wantBodyPart: "healthy sandbox not found",
		},
		{
			name: "running sandbox without an address is not routable",
			arrange: func(t *testing.T, r *registry.Registry) {
				putRunningTestRoute(t, r, "default--test-sandbox", "")
			},
			sandboxID:    "default--test-sandbox",
			wantCode:     502,
			wantDetails:  "sandbox_not_running",
			wantBodyPart: "healthy sandbox not found",
		},
		{
			name: "empty state is not routable",
			arrange: func(t *testing.T, r *registry.Registry) {
				putTestRoute(t, r, "default--test-sandbox", sandboxroute.Route{
					IP: "10.0.0.1", ResourceVersion: "1",
				})
			},
			sandboxID:    "default--test-sandbox",
			wantCode:     502,
			wantDetails:  "sandbox_not_running",
			wantBodyPart: "healthy sandbox not found",
		},
		{
			name:        "registry not ready at startup",
			sandboxID:   "opaque-id",
			wantCode:    503,
			wantDetails: "gateway_not_ready",
		},
		{
			name: "registry torn down after readiness",
			arrange: func(t *testing.T, r *registry.Registry) {
				putRunningTestRoute(t, r, "opaque-id", "10.0.0.1")
				r.SetReady(false)
			},
			sandboxID:   "opaque-id",
			wantCode:    503,
			wantDetails: "gateway_not_ready",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := useTestRegistry(t)
			if tt.arrange != nil {
				tt.arrange(t, r)
			}
			filter, callbacks := newTestFilter(DefaultConfig())
			var header api.RequestHeaderMap = newSandboxHeader(tt.sandboxID)
			if tt.request != nil {
				header = tt.request()
			}

			status := filter.DecodeHeaders(header, true)

			assert.Equal(t, api.LocalReply, status)
			assert.True(t, callbacks.decoderCallbacks.sendLocalReplyCalled)
			assert.Equal(t, tt.wantCode, callbacks.decoderCallbacks.replyStatusCode)
			assert.Equal(t, tt.wantDetails, callbacks.decoderCallbacks.replyDetails)
			if tt.wantBodyPart != "" {
				assert.Contains(t, callbacks.decoderCallbacks.replyBody, tt.wantBodyPart)
			}
		})
	}
}

// TestDecodeHeadersPassthrough covers the adapter-map-error branch: requests
// with no extractable sandbox identity continue to normal routing.
func TestDecodeHeadersPassthrough(t *testing.T) {
	tests := []struct {
		name    string
		request func() api.RequestHeaderMap
	}{
		{
			name:    "no extractable headers",
			request: func() api.RequestHeaderMap { return newMockRequestHeaderMap() },
		},
		{
			name:    "empty sandbox ID header",
			request: func() api.RequestHeaderMap { return newSandboxHeader("") },
		},
		{
			name:    "invalid host format",
			request: func() api.RequestHeaderMap { return newHostHeader("invalid-host-format.example.com") },
		},
		{
			name:    "invalid kruise path without port segment",
			request: func() api.RequestHeaderMap { return newKruisePathHeader("/kruise/sandbox1234") },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := useTestRegistry(t)
			putRunningTestRoute(t, r, "default--app1", "10.0.0.1")
			filter, callbacks := newTestFilter(DefaultConfig())

			status := filter.DecodeHeaders(tt.request(), true)

			assert.Equal(t, api.Continue, status)
			assert.False(t, callbacks.decoderCallbacks.sendLocalReplyCalled)
		})
	}
}

func TestDecodeHeadersRuntimeMTLSRouting(t *testing.T) {
	tests := []struct {
		name     string
		enabled  bool
		request  func() api.RequestHeaderMap
		wantMTLS bool
		wantHost string
		wantPath string
	}{
		{
			name: "disabled default port remains plaintext",
			request: func() api.RequestHeaderMap {
				header := newMockRequestHeaderMap()
				header.Set(DefaultSandboxHeaderName, "default--runtime-mtls")
				return header
			},
			wantHost: "10.0.0.9:49983",
		},
		{
			name:    "enabled default port",
			enabled: true,
			request: func() api.RequestHeaderMap {
				header := newMockRequestHeaderMap()
				header.Set(DefaultSandboxHeaderName, "default--runtime-mtls")
				return header
			},
			wantMTLS: true,
			wantHost: "10.0.0.9:49983",
		},
		{
			name:    "enabled explicit runtime port",
			enabled: true,
			request: func() api.RequestHeaderMap {
				header := newMockRequestHeaderMap()
				header.Set(DefaultSandboxHeaderName, "default--runtime-mtls")
				header.Set(DefaultSandboxPortHeader, "49983")
				return header
			},
			wantMTLS: true,
			wantHost: "10.0.0.9:49983",
		},
		{
			name:    "enabled hostname runtime port",
			enabled: true,
			request: func() api.RequestHeaderMap {
				return newHostHeader("49983-default--runtime-mtls.example.com")
			},
			wantMTLS: true,
			wantHost: "10.0.0.9:49983",
		},
		{
			name:    "enabled customized path runtime port",
			enabled: true,
			request: func() api.RequestHeaderMap {
				return newKruisePathHeader("/kruise/default--runtime-mtls/49983/health")
			},
			wantMTLS: true,
			wantHost: "10.0.0.9:49983",
			wantPath: "/health",
		},
		{
			name:    "enabled non-runtime port remains plaintext",
			enabled: true,
			request: func() api.RequestHeaderMap {
				header := newMockRequestHeaderMap()
				header.Set(DefaultSandboxHeaderName, "default--runtime-mtls")
				header.Set(DefaultSandboxPortHeader, "8080")
				return header
			},
			wantHost: "10.0.0.9:8080",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := useTestRegistry(t)
			putRunningTestRoute(t, r, "default--runtime-mtls", "10.0.0.9")

			cfg := DefaultConfig()
			cfg.EnableRuntimeMTLS = tt.enabled
			gatewayFilter, callbacks := newTestFilterWithDeps(cfg, NewFilterConfig(cfg).Adapter, nil)
			header := tt.request()

			status := gatewayFilter.DecodeHeaders(header, true)

			assert.Equal(t, api.Continue, status)
			assert.Equal(t, tt.wantHost, callbacks.streamInfo.dynamicMetadata.data["envoy.lb.original_dst"]["host"])
			metadata := callbacks.streamInfo.dynamicMetadata.data[runtimeMTLSMetadataNamespace]
			if tt.wantMTLS {
				assert.Equal(t, true, metadata[runtimeMTLSMetadataKey])
				assert.Equal(t, 1, callbacks.clearRouteCalls)
			} else {
				assert.Nil(t, metadata)
				assert.Zero(t, callbacks.clearRouteCalls)
			}
			if tt.wantPath != "" {
				path, ok := header.Get(":path")
				assert.True(t, ok)
				assert.Equal(t, tt.wantPath, path)
			}
		})
	}
}

// TestFilterFactory verifies domain dispatch and delegation of stream callbacks.
func TestFilterFactory(t *testing.T) {
	for _, tt := range []struct {
		name, host, sandboxHeader string
		sessionService            bool
		disabled                  bool
		headerPresent, authorized bool
		emptyHeader               bool
	}{
		{name: "sandbox", host: "8080-sandbox.example.com"},
		{name: "old sessionservice hostname", host: "8080-demo.team.svc.example.com"},
		{name: "disabled SessionService", host: "svc-8080-550e8400-e29b-41d4-a716-446655440000.example.com", disabled: true},
		{name: "disabled malformed SessionService", host: "svc-no-port.example.com", disabled: true},
		{name: "sessionservice", host: "svc-8080-550e8400-e29b-41d4-a716-446655440000.example.com", sessionService: true},
		{name: "malformed sessionservice", host: "svc-no-port.example.com", sessionService: true},
		{name: "service host with E2B header", host: "sandbox-gateway.gateway-system.svc.cluster.local", headerPresent: true},
		{name: "sessionservice host with E2B header", host: "svc-8080-550e8400-e29b-41d4-a716-446655440000.example.com", headerPresent: true},
		{name: "custom E2B header", host: "sandbox-gateway.gateway-system.svc.cluster.local", sandboxHeader: "custom-sandbox-id", headerPresent: true},
		{name: "empty E2B header", host: "sandbox-gateway.gateway-system.svc.cluster.local", headerPresent: true, emptyHeader: true},
		{name: "authorized E2B header", host: "sandbox-gateway.gateway-system.svc.cluster.local", headerPresent: true, authorized: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reg := useTestRegistry(t)
			activateTestRegistry(reg)
			putTestRoute(t, reg, "test--sandbox", sandboxroute.Route{IP: "127.0.0.1", State: sandboxstate.Running, AccessToken: "test-secret"})
			config := DefaultConfig()
			config.EnableAuth = true
			if tt.sandboxHeader != "" {
				config.SandboxHeaderName = tt.sandboxHeader
			}
			cfg := NewFilterConfig(config)
			if !tt.disabled {
				cfg.servingService = serving.NewService()
			}
			callbacks := newMockFilterCallbackHandler()
			filter := FilterFactory(cfg, callbacks)
			dispatcher, ok := filter.(*routingFilter)
			require.True(t, ok)
			header := newHostHeader(tt.host)
			if tt.headerPresent {
				header.Set(config.GetSandboxHeaderName(), "test--sandbox")
				if tt.emptyHeader {
					header.Set(config.GetSandboxHeaderName(), "")
				}
			}
			if tt.authorized {
				header.Set(accessTokenHeader, "test-secret")
			}
			status := filter.DecodeHeaders(header, true)
			if tt.sessionService {
				sf, ok := dispatcher.StreamFilter.(*sessionServiceFilter)
				require.True(t, ok)
				assert.Equal(t, cfg.Config, sf.config)
				response := &servingResponseHeader{*newMockRequestHeaderMap()}
				filter.EncodeHeaders(response, true)
				value, _ := response.Get("cache-control")
				assert.Equal(t, "no-store", value)
				filter.OnDestroy(api.Normal)
				assert.True(t, sf.destroyed)
			} else {
				sf, ok := dispatcher.StreamFilter.(*sandboxFilter)
				require.True(t, ok)
				assert.Equal(t, config.GetSandboxHeaderName(), sf.config.GetSandboxHeaderName())
				if tt.headerPresent && !tt.emptyHeader {
					if tt.authorized {
						assert.Equal(t, api.Continue, status)
						assert.False(t, callbacks.decoderCallbacks.sendLocalReplyCalled)
					} else {
						assert.Equal(t, api.LocalReply, status)
						assert.Equal(t, 401, callbacks.decoderCallbacks.replyStatusCode)
						assert.Equal(t, "unauthorized", callbacks.decoderCallbacks.replyDetails)
					}
				}
				assert.NotNil(t, sf.adapter)
				filter.OnDestroy(api.Normal)
				assert.True(t, sf.destroyed)
			}
		})
	}
}

// TestDecodeHeadersAccessTokenAuth tests access token authentication logic for
// routes that have not opted into JWT enforcement. Because EnableAuth and
// EnableJWTAuth govern disjoint sets of routes, these routes must be
// authenticated identically whether or not JWT mode is active.
func TestDecodeHeadersAccessTokenAuth(t *testing.T) {
	tests := []struct {
		name                string
		legacySVCDomain     bool
		disableAuth         bool
		enableJWTAuth       bool
		useKruisePath       bool
		routeAccessToken    string
		requestToken        string
		setTokenHeader      bool
		expectedStatus      api.StatusType
		expectLocalReply    bool
		expectedStatusCode  int
		expectedReplyDetail string
	}{
		{
			name:             "legacy E2B svc domain valid UUID token",
			legacySVCDomain:  true,
			routeAccessToken: "secret-token-123",
			requestToken:     "secret-token-123",
			setTokenHeader:   true,
			expectedStatus:   api.Continue,
		},
		{
			name:                "legacy E2B svc domain missing UUID token",
			legacySVCDomain:     true,
			routeAccessToken:    "secret-token-123",
			expectedStatus:      api.LocalReply,
			expectLocalReply:    true,
			expectedStatusCode:  401,
			expectedReplyDetail: "unauthorized",
		},
		{
			name:             "valid token - request matches route token",
			routeAccessToken: "secret-token-123",
			requestToken:     "secret-token-123",
			setTokenHeader:   true,
			expectedStatus:   api.Continue,
			expectLocalReply: false,
		},
		{
			name:                "invalid token - request token does not match",
			routeAccessToken:    "secret-token-123",
			requestToken:        "wrong-token",
			setTokenHeader:      true,
			expectedStatus:      api.LocalReply,
			expectLocalReply:    true,
			expectedStatusCode:  401,
			expectedReplyDetail: "unauthorized",
		},
		{
			name:                "missing token - route requires token but request has none",
			routeAccessToken:    "secret-token-123",
			requestToken:        "",
			setTokenHeader:      false,
			expectedStatus:      api.LocalReply,
			expectLocalReply:    true,
			expectedStatusCode:  401,
			expectedReplyDetail: "unauthorized",
		},
		{
			name:                "no token configured - missing request token is rejected",
			expectedStatus:      api.LocalReply,
			expectLocalReply:    true,
			expectedStatusCode:  401,
			expectedReplyDetail: "unauthorized",
		},
		{
			name:                "no token configured - arbitrary request token is rejected",
			requestToken:        "some-token",
			setTokenHeader:      true,
			expectedStatus:      api.LocalReply,
			expectLocalReply:    true,
			expectedStatusCode:  401,
			expectedReplyDetail: "unauthorized",
		},
		{
			name:                "no token configured - empty token header is rejected",
			setTokenHeader:      true,
			expectedStatus:      api.LocalReply,
			expectLocalReply:    true,
			expectedStatusCode:  401,
			expectedReplyDetail: "unauthorized",
		},
		{
			name:                "no token configured via kruise path",
			useKruisePath:       true,
			expectedStatus:      api.LocalReply,
			expectLocalReply:    true,
			expectedStatusCode:  401,
			expectedReplyDetail: "unauthorized",
		},
		{
			name:                "JWT mode rejects a route without a UUID token",
			enableJWTAuth:       true,
			expectedStatus:      api.LocalReply,
			expectLocalReply:    true,
			expectedStatusCode:  401,
			expectedReplyDetail: "unauthorized",
		},
		{
			name:           "auth disabled allows a route without a UUID token",
			disableAuth:    true,
			expectedStatus: api.Continue,
		},
		{
			name:           "JWT mode without the baseline allows a route without a UUID token",
			disableAuth:    true,
			enableJWTAuth:  true,
			expectedStatus: api.Continue,
		},
		{
			name:             "auth disabled skips validation despite route token",
			disableAuth:      true,
			routeAccessToken: "secret-token-123",
			expectedStatus:   api.Continue,
			expectLocalReply: false,
		},
		{
			name:             "valid token via kruise path",
			useKruisePath:    true,
			routeAccessToken: "kruise-secret",
			requestToken:     "kruise-secret",
			setTokenHeader:   true,
			expectedStatus:   api.Continue,
			expectLocalReply: false,
		},
		{
			name:                "invalid token via kruise path",
			useKruisePath:       true,
			routeAccessToken:    "kruise-secret",
			requestToken:        "wrong-token",
			setTokenHeader:      true,
			expectedStatus:      api.LocalReply,
			expectLocalReply:    true,
			expectedStatusCode:  401,
			expectedReplyDetail: "unauthorized",
		},
		{
			// Migrating a UUID deployment to JWT must not drop the baseline.
			name:             "JWT mode keeps the UUID baseline",
			enableJWTAuth:    true,
			routeAccessToken: "secret-token-123",
			requestToken:     "secret-token-123",
			setTokenHeader:   true,
			expectedStatus:   api.Continue,
			expectLocalReply: false,
		},
		{
			name:                "JWT mode rejects a mismatched UUID token",
			enableJWTAuth:       true,
			routeAccessToken:    "secret-token-123",
			requestToken:        "wrong-token",
			setTokenHeader:      true,
			expectedStatus:      api.LocalReply,
			expectLocalReply:    true,
			expectedStatusCode:  401,
			expectedReplyDetail: "unauthorized",
		},
		{
			// Migrating an unauthenticated deployment straight to JWT must not
			// start validating traffic that was previously allowed through, even
			// though every Sandbox carries a runtime access token annotation.
			name:             "JWT mode without the baseline ignores a mismatched token",
			disableAuth:      true,
			enableJWTAuth:    true,
			routeAccessToken: "secret-token-123",
			requestToken:     "wrong-token",
			setTokenHeader:   true,
			expectedStatus:   api.Continue,
			expectLocalReply: false,
		},
		{
			name:             "JWT mode without the baseline allows a missing token",
			disableAuth:      true,
			enableJWTAuth:    true,
			routeAccessToken: "secret-token-123",
			setTokenHeader:   false,
			expectedStatus:   api.Continue,
			expectLocalReply: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := useTestRegistry(t)
			sandboxID := "default--auth-sandbox"
			port := "49983"
			if tt.legacySVCDomain {
				sandboxID, port = "test-id", "8080"
			}
			putTestRoute(t, r, sandboxID, sandboxroute.Route{
				IP:              "10.0.0.1",
				State:           sandboxstate.Running,
				ResourceVersion: "1",
				AccessToken:     tt.routeAccessToken,
			})

			cfg := DefaultConfig()
			cfg.EnableAuth = !tt.disableAuth
			cfg.EnableJWTAuth = tt.enableJWTAuth
			var manager JWTAuthManager
			if tt.enableJWTAuth {
				// The manager exposes no verifier, so a regression that routed these
				// requests through JWT verification would surface as a 503 instead of
				// silently passing.
				manager = &fakeJWTAuthManager{}
			}
			filter, mockCallbacks := newTestFilterWithDeps(cfg, defaultTestAdapter(), manager)

			var header api.RequestHeaderMap
			if tt.legacySVCDomain {
				header = newHostHeader("8080-test-id.svc.example.com")
			} else if tt.useKruisePath {
				header = newKruisePathHeader("/kruise/default--auth-sandbox/49983/api/v1/data")
			} else {
				header = newSandboxHeader("default--auth-sandbox")
			}
			if tt.setTokenHeader {
				header.Set("x-access-token", tt.requestToken)
			}
			header.Set(DefaultTrafficAccessTokenHeader, "unused-jwt")

			status := filter.DecodeHeaders(header, true)

			assert.Equal(t, tt.expectedStatus, status)
			assert.Equal(t, tt.expectLocalReply, mockCallbacks.decoderCallbacks.sendLocalReplyCalled)
			// JWT mode owns the traffic token header and strips the one a client sent
			// for a non-opted-in route. With the capability off the gateway does not
			// read that header, so it reaches the workload untouched.
			_, trafficTokenPresent := header.Get(DefaultTrafficAccessTokenHeader)
			assert.Equal(t, !tt.enableJWTAuth, trafficTokenPresent)
			if tt.expectLocalReply {
				assert.Equal(t, tt.expectedStatusCode, mockCallbacks.decoderCallbacks.replyStatusCode)
				assert.Equal(t, tt.expectedReplyDetail, mockCallbacks.decoderCallbacks.replyDetails)
				assert.Contains(t, mockCallbacks.decoderCallbacks.replyBody, "unauthorized")
				assert.NotContains(t, mockCallbacks.streamInfo.dynamicMetadata.data, "envoy.lb.original_dst")
			} else {
				// Verify upstream was set correctly for successful cases
				metadata := mockCallbacks.streamInfo.dynamicMetadata.data["envoy.lb.original_dst"]
				assert.NotNil(t, metadata)
				assert.Equal(t, "10.0.0.1:"+port, metadata["host"])
			}
		})
	}
}

// TestDecodeHeadersWakeOnTrafficDisabled verifies that when EnableWakeOnTraffic
// is false, a paused sandbox with WakeOnTraffic=true is NOT woken and returns 502.
func TestDecodeHeadersWakeOnTrafficDisabled(t *testing.T) {
	r := useTestRegistry(t)
	putTestRoute(t, r, "default--paused-sbx", sandboxroute.Route{
		IP:            "10.0.0.1",
		Namespace:     "default",
		Name:          "paused-sbx",
		State:         sandboxstate.Paused,
		WakeOnTraffic: true,
	})

	cfg := DefaultConfig()
	// EnableWakeOnTraffic is false by default
	filter, mockCallbacks := newTestFilter(cfg)

	status := filter.DecodeHeaders(newSandboxHeader("default--paused-sbx"), true)

	assert.Equal(t, api.LocalReply, status)
	assert.True(t, mockCallbacks.decoderCallbacks.sendLocalReplyCalled)
	assert.Equal(t, 502, mockCallbacks.decoderCallbacks.replyStatusCode)
	assert.Equal(t, "sandbox_not_running", mockCallbacks.decoderCallbacks.replyDetails)
}

// TestDecodeHeadersWakeOnTrafficRouteNotEnabled verifies that when the route's
// WakeOnTraffic flag is false and no wake annotation exists in the cache, a
// paused sandbox is NOT woken even if the filter has EnableWakeOnTraffic=true.
func TestDecodeHeadersWakeOnTrafficRouteNotEnabled(t *testing.T) {
	r := useTestRegistry(t)
	putTestRoute(t, r, "default--paused-sbx", sandboxroute.Route{
		IP:            "10.0.0.1",
		Namespace:     "default",
		Name:          "paused-sbx",
		State:         sandboxstate.Paused,
		WakeOnTraffic: false,
	})

	// No wake annotation in the cache, so the fallback also fails. The UID
	// matches putTestRoute's default ("test-"+id) so the stale-route fence
	// passes and the test exercises the annotation branch.
	cacheProvider, _, err := cachetest.NewTestCache(t, &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "paused-sbx",
			Namespace: "default",
			UID:       types.UID("test-default--paused-sbx"),
		},
	})
	require.NoError(t, err)
	wake.InitWaker(cacheProvider)
	t.Cleanup(func() { wake.InitWaker(nil) })

	cfg := DefaultConfig()
	cfg.EnableWakeOnTraffic = true
	filter, mockCallbacks := newTestFilter(cfg)

	status := filter.DecodeHeaders(newSandboxHeader("default--paused-sbx"), true)

	assert.Equal(t, api.LocalReply, status)
	assert.Equal(t, 502, mockCallbacks.decoderCallbacks.replyStatusCode)
	assert.Equal(t, "sandbox_not_running", mockCallbacks.decoderCallbacks.replyDetails)
}

// TestDecodeHeadersWakeOnTrafficNoWaker verifies that when EnableWakeOnTraffic
// is true and the route has WakeOnTraffic=true but the waker is nil (not
// initialized), the filter falls through to the 502 "not running" path.
func TestDecodeHeadersWakeOnTrafficNoWaker(t *testing.T) {
	wake.InitWaker(nil)
	t.Cleanup(func() { wake.InitWaker(nil) })

	r := useTestRegistry(t)
	putTestRoute(t, r, "default--paused-sbx", sandboxroute.Route{
		IP:            "10.0.0.1",
		Namespace:     "default",
		Name:          "paused-sbx",
		State:         sandboxstate.Paused,
		WakeOnTraffic: true,
	})

	cfg := DefaultConfig()
	cfg.EnableWakeOnTraffic = true
	cfg.WakeTimeoutSeconds = 30
	filter, mockCallbacks := newTestFilter(cfg)

	// Waker is nil (default state when InitWaker hasn't been called)
	status := filter.DecodeHeaders(newSandboxHeader("default--paused-sbx"), true)

	assert.Equal(t, api.LocalReply, status)
	assert.Equal(t, 502, mockCallbacks.decoderCallbacks.replyStatusCode)
	assert.Equal(t, "sandbox_not_running", mockCallbacks.decoderCallbacks.replyDetails)
}

// TestDecodeHeadersWakeOnTrafficPausedWithRunning verifies that a running sandbox
// with WakeOnTraffic=true passes through without attempting wake.
func TestDecodeHeadersWakeOnTrafficPausedWithRunning(t *testing.T) {
	r := useTestRegistry(t)
	putTestRoute(t, r, "default--running-wakeable", sandboxroute.Route{
		IP:            "10.0.0.5",
		Namespace:     "default",
		Name:          "running-wakeable",
		State:         sandboxstate.Running,
		WakeOnTraffic: true,
	})

	cfg := DefaultConfig()
	cfg.EnableWakeOnTraffic = true
	filter, mockCallbacks := newTestFilter(cfg)

	status := filter.DecodeHeaders(newSandboxHeader("default--running-wakeable"), true)

	// Already running → no wake attempt, continue
	assert.Equal(t, api.Continue, status)
	assert.False(t, mockCallbacks.decoderCallbacks.sendLocalReplyCalled)

	metadata := mockCallbacks.streamInfo.dynamicMetadata.data["envoy.lb.original_dst"]
	assert.NotNil(t, metadata)
	assert.Equal(t, "10.0.0.5:49983", metadata["host"])
}

func TestDecodeHeadersJWTAuthentication(t *testing.T) {
	const (
		sandboxID  = "default--jwt-sandbox"
		sandboxUID = "sandbox-uid"
	)
	tests := []struct {
		name             string
		managerState     string
		claims           *oidc.TrafficAccessTokenClaims
		verifyErr        error
		routeToken       string
		headerName       string
		requestJWT       string
		expectStatus     api.StatusType
		expectHTTPCode   int
		expectJWTRemoved bool
		skipRouteAuth    bool
	}{
		{
			name:             "route without JWT requirement skips JWT verification",
			managerState:     "missing",
			routeToken:       "runtime-token",
			requestJWT:       "unused-jwt",
			expectStatus:     api.Continue,
			expectJWTRemoved: true,
			skipRouteAuth:    true,
		},
		{
			name:         "valid JWT ignores route UUID",
			managerState: "ready",
			claims: &oidc.TrafficAccessTokenClaims{Sandbox: oidc.SandboxClaims{
				SandboxID: sandboxID, SandboxUID: sandboxUID,
			}},
			routeToken:       "different-route-token",
			requestJWT:       "valid-jwt",
			expectStatus:     api.Continue,
			expectJWTRemoved: true,
		},
		{
			name:         "valid JWT with empty route token",
			managerState: "ready",
			claims: &oidc.TrafficAccessTokenClaims{Sandbox: oidc.SandboxClaims{
				SandboxID: sandboxID, SandboxUID: sandboxUID,
			}},
			requestJWT:       "valid-jwt",
			expectStatus:     api.Continue,
			expectJWTRemoved: true,
		},
		{
			name:         "custom JWT header",
			managerState: "ready",
			claims: &oidc.TrafficAccessTokenClaims{Sandbox: oidc.SandboxClaims{
				SandboxID: sandboxID, SandboxUID: sandboxUID,
			}},
			headerName:       "x-custom-jwt",
			requestJWT:       "custom-jwt",
			expectStatus:     api.Continue,
			expectJWTRemoved: true,
		},
		{
			name:           "missing JWT",
			managerState:   "ready",
			verifyErr:      errors.New("token must not be empty"),
			expectStatus:   api.LocalReply,
			expectHTTPCode: http.StatusForbidden,
		},
		{
			name:           "invalid JWT",
			managerState:   "ready",
			requestJWT:     "invalid-jwt",
			verifyErr:      errors.New("invalid signature"),
			expectStatus:   api.LocalReply,
			expectHTTPCode: http.StatusForbidden,
		},
		{
			name:         "sandbox ID mismatch",
			managerState: "ready",
			requestJWT:   "valid-jwt",
			claims: &oidc.TrafficAccessTokenClaims{Sandbox: oidc.SandboxClaims{
				SandboxID: "other", SandboxUID: sandboxUID,
			}},
			expectStatus:   api.LocalReply,
			expectHTTPCode: http.StatusForbidden,
		},
		{
			name:         "sandbox UID mismatch",
			managerState: "ready",
			requestJWT:   "valid-jwt",
			claims: &oidc.TrafficAccessTokenClaims{Sandbox: oidc.SandboxClaims{
				SandboxID: sandboxID, SandboxUID: "other",
			}},
			expectStatus:   api.LocalReply,
			expectHTTPCode: http.StatusForbidden,
		},
		{
			name:           "manager missing",
			managerState:   "missing",
			requestJWT:     "valid-jwt",
			expectStatus:   api.LocalReply,
			expectHTTPCode: http.StatusServiceUnavailable,
		},
		{
			name:           "verifier initializing",
			managerState:   "initializing",
			requestJWT:     "valid-jwt",
			expectStatus:   api.LocalReply,
			expectHTTPCode: http.StatusServiceUnavailable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			putTestRoute(t, useTestRegistry(t), sandboxID, sandboxroute.Route{
				ID: sandboxID, UID: types.UID(sandboxUID), IP: "10.0.0.1",
				State: sandboxstate.Running, ResourceVersion: "1", AccessToken: tt.routeToken,
				RequireTrafficAuth: !tt.skipRouteAuth,
			})

			headerName := tt.headerName
			if headerName == "" {
				headerName = DefaultTrafficAccessTokenHeader
			}
			cfg := DefaultConfig()
			cfg.EnableAuth = true
			cfg.EnableJWTAuth = true
			cfg.TrafficAccessTokenHeader = headerName
			var manager JWTAuthManager
			var verifier *fakeJWTVerifier
			switch tt.managerState {
			case "ready":
				verifier = &fakeJWTVerifier{claims: tt.claims, err: tt.verifyErr}
				manager = &fakeJWTAuthManager{verifier: verifier}
			case "initializing":
				manager = &fakeJWTAuthManager{}
			}
			filter, callbacks := newTestFilterWithDeps(cfg, defaultTestAdapter(), manager)
			header := newSandboxHeader(sandboxID)
			header.Set(accessTokenHeader, "runtime-token")
			if tt.requestJWT != "" {
				header.Set(headerName, tt.requestJWT)
			}

			status := filter.DecodeHeaders(header, false)
			assert.Equal(t, tt.expectStatus, status)
			assert.Equal(t, tt.expectHTTPCode, callbacks.decoderCallbacks.replyStatusCode)
			assert.Equal(t, "runtime-token", header.GetRaw(accessTokenHeader), "x-access-token must be preserved")
			_, jwtPresent := header.Get(headerName)
			assert.Equal(t, !tt.expectJWTRemoved && tt.requestJWT != "", jwtPresent)
			if verifier != nil {
				assert.Equal(t, tt.requestJWT, verifier.rawJWT)
			}
		})
	}
}

func TestDecodeHeadersRequiredJWTWithoutJWTMode(t *testing.T) {
	const sandboxID = "default--jwt-required"
	tests := []struct {
		name       string
		enableAuth bool
	}{
		{name: "authentication disabled"},
		{name: "UUID authentication enabled", enableAuth: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			putTestRoute(t, useTestRegistry(t), sandboxID, sandboxroute.Route{
				ID: sandboxID, IP: "10.0.0.1", State: sandboxstate.Running,
				ResourceVersion: "1", RequireTrafficAuth: true,
			})

			cfg := DefaultConfig()
			cfg.EnableAuth = tt.enableAuth
			filter, callbacks := newTestFilter(cfg)
			header := newSandboxHeader(sandboxID)

			status := filter.DecodeHeaders(header, false)
			assert.Equal(t, api.LocalReply, status)
			assert.Equal(t, http.StatusServiceUnavailable, callbacks.decoderCallbacks.replyStatusCode)
			assert.Equal(t, "jwt_verifier_not_ready", callbacks.decoderCallbacks.replyDetails)
		})
	}
}

// TestDecodeHeadersWakeOnTrafficCacheFallback verifies that when
// route.WakeOnTraffic is false (registry not yet synced) but the informer
// cache has the wake-on-ingress-traffic rule, the filter still attempts wake
// asynchronously. Returns api.Running, and the goroutine sends 503 on
// wake failure.
func TestDecodeHeadersWakeOnTrafficCacheFallback(t *testing.T) {
	r := useTestRegistry(t)
	// Registry has WakeOnTraffic=false (simulating sync delay)
	putTestRoute(t, r, "default--cache-fallback", sandboxroute.Route{
		IP:            "10.0.0.1",
		Namespace:     "default",
		Name:          "cache-fallback",
		State:         sandboxstate.Paused,
		WakeOnTraffic: false,
	})

	// Create sandbox with the wake rule in the informer cache. The UID
	// matches putTestRoute's default ("test-"+id) so the stale-route fence
	// passes.
	sbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cache-fallback",
			Namespace: "default",
			UID:       types.UID("test-default--cache-fallback"),
		},
		Spec: agentsv1alpha1.SandboxSpec{
			AutoPausePolicy: &agentsv1alpha1.AutoPausePolicy{
				Resume: &agentsv1alpha1.ResumePolicy{
					OnIngressTraffic: &agentsv1alpha1.IngressTrafficRule{},
				},
			},
		},
	}
	cacheProvider, _, err := cachetest.NewTestCache(t, sbx)
	if err != nil {
		t.Fatalf("failed to create test cache: %v", err)
	}

	// Initialize the package-level waker with the test cache
	wake.InitWaker(cacheProvider)
	t.Cleanup(func() {
		wake.InitWaker(nil)
	})

	cfg := DefaultConfig()
	cfg.EnableWakeOnTraffic = true
	cfg.WakeTimeoutSeconds = 5
	done := make(chan struct{}, 1)
	mockCallbacks := &mockFilterCallbackHandler{
		streamInfo:       newMockStreamInfo(),
		decoderCallbacks: &mockDecoderFilterCallbacks{done: done},
	}
	filter := &sandboxFilter{callbacks: mockCallbacks, config: cfg, adapter: defaultTestAdapter()}

	header := newMockRequestHeaderMap()
	header.Set(DefaultSandboxHeaderName, "default--cache-fallback")

	status := filter.DecodeHeaders(header, true)

	// DecodeHeaders should return Running (async wake in progress).
	assert.Equal(t, api.Running, status)

	// Wait for the async goroutine to complete.
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for async wake completion")
	}

	// The filter should have sent a 503 (wake failed) because the sandbox
	// is not actually resumable in this test setup.
	assert.True(t, mockCallbacks.decoderCallbacks.sendLocalReplyCalled)
	assert.Equal(t, 503, mockCallbacks.decoderCallbacks.replyStatusCode)
	assert.Equal(t, "sandbox_wake_failed", mockCallbacks.decoderCallbacks.replyDetails)
	// The body must stay generic: Kubernetes API error details must not be
	// echoed to external callers.
	assert.Equal(t, "sandbox wake failed", mockCallbacks.decoderCallbacks.replyBody)
}

// TestDecodeHeadersWakeOnTrafficCacheFallbackNoAnnotation verifies that when
// both route.WakeOnTraffic is false and the informer cache does NOT have the
// annotation, the filter does NOT attempt wake and returns 502.
func TestDecodeHeadersWakeOnTrafficCacheFallbackNoAnnotation(t *testing.T) {
	r := useTestRegistry(t)
	putTestRoute(t, r, "default--no-annot-fallback", sandboxroute.Route{
		IP:            "10.0.0.1",
		Namespace:     "default",
		Name:          "no-annot-fallback",
		State:         sandboxstate.Paused,
		WakeOnTraffic: false,
	})

	// Create sandbox WITHOUT wake annotation in the informer cache. The UID
	// matches putTestRoute's default ("test-"+id) so the stale-route fence
	// passes and the test exercises the annotation branch.
	sbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "no-annot-fallback",
			Namespace: "default",
			UID:       types.UID("test-default--no-annot-fallback"),
		},
	}
	cacheProvider, _, err := cachetest.NewTestCache(t, sbx)
	if err != nil {
		t.Fatalf("failed to create test cache: %v", err)
	}

	wake.InitWaker(cacheProvider)
	t.Cleanup(func() {
		wake.InitWaker(nil)
	})

	cfg := DefaultConfig()
	cfg.EnableWakeOnTraffic = true
	cfg.WakeTimeoutSeconds = 5
	mockCallbacks := newMockFilterCallbackHandler()
	filter := &sandboxFilter{callbacks: mockCallbacks, config: cfg, adapter: defaultTestAdapter()}

	header := newMockRequestHeaderMap()
	header.Set(DefaultSandboxHeaderName, "default--no-annot-fallback")

	status := filter.DecodeHeaders(header, true)

	// No annotation in cache -> no wake attempt -> 502 not_running
	assert.Equal(t, api.LocalReply, status)
	assert.Equal(t, 502, mockCallbacks.decoderCallbacks.replyStatusCode)
	assert.Equal(t, "sandbox_not_running", mockCallbacks.decoderCallbacks.replyDetails)
}

// TestIsEnvoyStreamGonePanic tests the pure function that detects known
// Envoy panic messages indicating the stream has been finished or the
// filter destroyed.
func TestIsEnvoyStreamGonePanic(t *testing.T) {
	tests := []struct {
		name      string
		recovered interface{}
		want      bool
	}{
		{
			name:      "request finished panic",
			recovered: "request has been finished",
			want:      true,
		},
		{
			name:      "filter destroyed panic",
			recovered: "golang filter has been destroyed",
			want:      true,
		},
		{
			name:      "partial match request finished",
			recovered: "error: request has been finished unexpectedly",
			want:      true,
		},
		{
			name:      "unrelated panic message",
			recovered: "something else went wrong",
			want:      false,
		},
		{
			name:      "non-string panic",
			recovered: 42,
			want:      false,
		},
		{
			name:      "nil panic",
			recovered: nil,
			want:      false,
		},
		{
			name:      "empty string",
			recovered: "",
			want:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isEnvoyStreamGonePanic(tt.recovered)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestOnDestroyCancelsContext verifies that OnDestroy() cancels the in-flight
// wake context, causing the async goroutine to exit via context.Canceled.
func TestOnDestroyCancelsContext(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EnableWakeOnTraffic = true
	mockCallbacks := newMockFilterCallbackHandler()
	filter := &sandboxFilter{callbacks: mockCallbacks, config: cfg, adapter: defaultTestAdapter()}

	// Simulate the state after DecodeHeaders launches async wake
	ctx, cancel := context.WithCancel(context.Background())
	filter.mu.Lock()
	filter.cancel = cancel
	filter.mu.Unlock()

	// Verify context is not yet canceled
	select {
	case <-ctx.Done():
		t.Fatal("context should not be canceled before OnDestroy")
	default:
	}

	// Call OnDestroy (simulates Envoy destroying the filter/stream)
	filter.OnDestroy(api.Normal)

	// Verify context is now canceled
	select {
	case <-ctx.Done():
		// expected
	default:
		t.Fatal("context should be canceled after OnDestroy")
	}

	// Verify destroyed flag is set
	filter.mu.Lock()
	assert.True(t, filter.destroyed)
	filter.mu.Unlock()
}

type wakeCase struct {
	name         string
	unauthorized bool
	ruleChanged  bool
	peerUID      types.UID
	terminating  bool
	staleReady   bool
	expired      bool
	update       func(*agentsv1alpha1.Sandbox)
	wantHost     string
}

func TestWakeAndContinue(t *testing.T) {
	for _, tt := range []wakeCase{
		{name: "running", wantHost: "10.0.0.1:49983"},
		{name: "unauthorized", unauthorized: true},
		{name: "rule changed after preflight", ruleChanged: true},
		{name: "newer peer address", peerUID: "uid-async-wake", wantHost: "10.0.0.2:49983"},
		{name: "replaced", peerUID: "replacement"},
		{name: "terminating at confirmation", terminating: true},
		{name: "ready version lags known local write", staleReady: true},
		{name: "expired at confirmation with the same version", expired: true},
		{name: "local expiry stops this request even if a peer saw an extension", expired: true, update: func(box *agentsv1alpha1.Sandbox) {
			box.Spec.ShutdownTime = &metav1.Time{Time: time.Now().Add(time.Hour)}
		}},
		{name: "newer peer route retains the expired deadline", expired: true, update: func(box *agentsv1alpha1.Sandbox) {
			box.Annotations["unrelated"] = "changed"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testWakeAndContinue(t, tt)
			})
		})
	}
}

func testWakeAndContinue(t *testing.T, tt wakeCase) {
	r := useTestRegistry(t)

	const sandboxID = "default--async-wake"
	sbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "async-wake",
			Namespace:       "default",
			UID:             "uid-async-wake",
			Annotations:     map[string]string{agentsv1alpha1.AnnotationRuntimeAccessToken: "token"},
			ResourceVersion: "10",
		},
		Spec: agentsv1alpha1.SandboxSpec{
			Paused: true,
			AutoPausePolicy: &agentsv1alpha1.AutoPausePolicy{
				Resume: &agentsv1alpha1.ResumePolicy{
					OnIngressTraffic: &agentsv1alpha1.IngressTrafficRule{
						RequestMatches: []agentsv1alpha1.IngressTrafficRequestMatch{{Headers: []agentsv1alpha1.IngressTrafficHeaderMatch{
							{Name: "X-Wake", Values: []string{"yes"}},
						}}},
					},
				},
			},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxPaused,
			Conditions: []metav1.Condition{
				{Type: string(agentsv1alpha1.SandboxConditionPaused), Status: metav1.ConditionTrue},
			},
		},
	}
	t.Cleanup(func() { expectations.ResourceVersionExpectationDelete(sbx) })
	if tt.expired {
		sbx.Spec.ShutdownTime = &metav1.Time{Time: time.Now().Add(time.Second)}
	}
	paused, err := crroute.OrdinaryRoute(sbx)
	require.NoError(t, err)
	putTestRoute(t, r, sandboxID, paused)

	provider, _, err := cachetest.NewTestCache(t, sbx)
	require.NoError(t, err)
	writes := 0
	expired := tt.expired
	wake.InitWaker(cachetest.InterceptClient(provider, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrl.WithWatch, key ctrl.ObjectKey, obj ctrl.Object, opts ...ctrl.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			box := obj.(*agentsv1alpha1.Sandbox)
			if tt.ruleChanged && box.ResourceVersion == sbx.ResourceVersion {
				// The preflight read still returns the original matcher.
				changed := box.DeepCopy()
				changed.Spec.AutoPausePolicy.Resume.OnIngressTraffic.RequestMatches[0].Headers[0].Values = []string{"other"}
				return c.Update(ctx, changed)
			}
			if box.Status.Phase == agentsv1alpha1.SandboxRunning {
				if tt.terminating {
					now := metav1.Now()
					box.DeletionTimestamp = &now
				}
				if tt.staleReady {
					newer := box.DeepCopy()
					newer.ResourceVersion = "1000"
					expectations.ResourceVersionExpectationExpect(newer)
				}
			}
			if expired && box.Status.Phase == agentsv1alpha1.SandboxRunning {
				expired = false
				// The registry sees Running before the local confirmation
				// crosses ShutdownTime, possibly with a newer deadline.
				published := box.DeepCopy()
				if tt.update != nil {
					tt.update(published)
					if err := c.Update(ctx, published); err != nil {
						return err
					}
					published.Status.PodInfo.PodIP = "10.0.0.2"
					if err := c.Status().Update(ctx, published); err != nil {
						return err
					}
				}
				route, err := crroute.OrdinaryRoute(published)
				if err != nil {
					return err
				}
				assert.True(t, route.CanRouteTraffic())
				assert.Equal(t, sandboxroute.EventResultApplied, r.Upsert(route).Result)
				time.Sleep(2 * time.Second)
			}
			return nil
		},
		Patch: func(ctx context.Context, c ctrl.WithWatch, obj ctrl.Object, patch ctrl.Patch, opts ...ctrl.PatchOption) error {
			writes++
			if err := c.Patch(ctx, obj, patch, opts...); err != nil {
				return err
			}
			if tt.peerUID != "" {
				// A newer registry observation wins over the original wake result.
				result := r.Upsert(sandboxroute.Route{
					ID: sandboxID, Namespace: sbx.Namespace, Name: sbx.Name, UID: tt.peerUID, IP: "10.0.0.2", AccessToken: paused.AccessToken,
					State: sandboxstate.Running, ResourceVersion: "1000",
				})
				assert.Equal(t, sandboxroute.EventResultApplied, result.Result)
			}
			running := obj.(*agentsv1alpha1.Sandbox).DeepCopy()
			running.Status.Phase = agentsv1alpha1.SandboxRunning
			running.Status.PodInfo.PodIP = "10.0.0.1"
			running.Status.Conditions = []metav1.Condition{
				{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue},
			}
			return c.Status().Update(ctx, running)
		},
	}))
	t.Cleanup(func() { wake.InitWaker(nil) })

	cfg := DefaultConfig()
	cfg.EnableAuth = true
	cfg.EnableWakeOnTraffic = true
	cfg.WakeTimeoutSeconds = 30
	// The wake request targets the runtime port, so with runtime mTLS
	// enabled the resumed request must take the same mTLS path a normal
	// Running request would.
	cfg.EnableRuntimeMTLS = true

	done := make(chan struct{}, 1)
	mockCallbacks := &mockFilterCallbackHandler{
		streamInfo:       newMockStreamInfo(),
		decoderCallbacks: &mockDecoderFilterCallbacks{done: done},
	}
	filter := &sandboxFilter{callbacks: mockCallbacks, config: cfg, adapter: defaultTestAdapter()}

	// Launch async wake
	header := newMockRequestHeaderMap()
	header.Set(DefaultSandboxHeaderName, sandboxID)
	header.Add("x-wake", "no")
	header.Add("x-wake", "yes")

	if tt.unauthorized {
		require.Equal(t, api.LocalReply, filter.DecodeHeaders(header, true))
		synctest.Wait()
		assert.Equal(t, 401, mockCallbacks.decoderCallbacks.replyStatusCode)
		assert.Zero(t, writes)
		return
	}
	header.Set(accessTokenHeader, "token")
	require.Equal(t, api.Running, filter.DecodeHeaders(header, true))

	// Wait for async completion
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for async wake completion")
	}

	if tt.ruleChanged {
		assert.Zero(t, writes)
	}
	if tt.wantHost == "" {
		assert.Equal(t, 502, mockCallbacks.decoderCallbacks.replyStatusCode)
		assert.Equal(t, "sandbox_not_running", mockCallbacks.decoderCallbacks.replyDetails)
		assert.False(t, mockCallbacks.decoderCallbacks.continueCalled)
		assert.True(t, mockCallbacks.decoderCallbacks.sendLocalReplyCalled)
		assert.Empty(t, mockCallbacks.streamInfo.dynamicMetadata.data["envoy.lb.original_dst"])
		if tt.terminating || tt.staleReady {
			current, ok := r.Get(sandboxID)
			require.True(t, ok)
			assert.Equal(t, paused, current)
		}
		if tt.update != nil {
			// The old confirmation must not overwrite the newer peer route.
			current, ok := r.Get(sandboxID)
			require.True(t, ok)
			assert.Equal(t, "10.0.0.2", current.IP)
		}
		return
	}
	// Verify Continue was called (not SendLocalReply)
	assert.True(t, mockCallbacks.decoderCallbacks.continueCalled,
		"Continue should be called on successful wake")
	assert.Equal(t, api.Continue, mockCallbacks.decoderCallbacks.continueStatus)
	assert.False(t, mockCallbacks.decoderCallbacks.sendLocalReplyCalled,
		"SendLocalReply should not be called on successful wake")

	// Verify upstream metadata was set
	metadata := mockCallbacks.streamInfo.dynamicMetadata.data["envoy.lb.original_dst"]
	assert.NotNil(t, metadata)
	assert.Equal(t, tt.wantHost, metadata["host"])

	// Verify the resumed request takes the runtime mTLS path like a
	// normal Running request: mTLS dynamic metadata set and route cache
	// cleared.
	mtlsMetadata := mockCallbacks.streamInfo.dynamicMetadata.data[runtimeMTLSMetadataNamespace]
	assert.Equal(t, true, mtlsMetadata[runtimeMTLSMetadataKey])
	assert.Equal(t, 1, mockCallbacks.clearRouteCalls)
}

// TestShouldWakeSandbox tests the branches of shouldWakeSandbox that do not
// require a real sandbox route registry.
func TestShouldWakeSandbox(t *testing.T) {
	// Initialize a waker backed by a cache holding the sandbox the valid
	// routes below point at; the UID fence compares the route UID against
	// this object.
	sbxUID := types.UID("sbx-uid")
	sbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sbx",
			Namespace: "default",
			UID:       sbxUID,
		},
	}
	// navOnly restricts wake to browser page navigations, plus requests from
	// non-browser clients that send an explicit wake header.
	navOnlyUID := types.UID("nav-only-uid")
	navOnly := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nav-only",
			Namespace: "default",
			UID:       navOnlyUID,
		},
		Spec: agentsv1alpha1.SandboxSpec{
			AutoPausePolicy: &agentsv1alpha1.AutoPausePolicy{
				Resume: &agentsv1alpha1.ResumePolicy{
					OnIngressTraffic: &agentsv1alpha1.IngressTrafficRule{
						RequestMatches: []agentsv1alpha1.IngressTrafficRequestMatch{
							{Headers: []agentsv1alpha1.IngressTrafficHeaderMatch{
								{Name: "Sec-Fetch-Mode", Values: []string{"navigate"}},
							}},
							{Headers: []agentsv1alpha1.IngressTrafficHeaderMatch{
								{Name: "X-Sandbox-Wake", Values: []string{"true"}},
							}},
						},
					},
				},
			},
		},
	}
	cacheProvider, _, err := cachetest.NewTestCache(t, sbx, navOnly)
	require.NoError(t, err)
	wake.InitWaker(cacheProvider)
	t.Cleanup(func() { wake.InitWaker(nil) })
	waker := wake.GetWaker()
	pausedRoute := sandboxroute.Route{
		Namespace:     "default",
		Name:          "sbx",
		UID:           sbxUID,
		State:         sandboxstate.Paused,
		WakeOnTraffic: true,
	}
	navOnlyRoute := sandboxroute.Route{
		Namespace:     "default",
		Name:          "nav-only",
		UID:           navOnlyUID,
		State:         sandboxstate.Paused,
		WakeOnTraffic: true,
	}

	tests := []struct {
		name       string
		route      sandboxroute.Route
		enableWake bool
		waker      *wake.Waker
		headers    map[string]string
		want       bool
	}{
		{
			name: "state not paused returns false",
			route: sandboxroute.Route{
				Namespace:     "default",
				Name:          "sbx",
				State:         sandboxstate.Creating,
				WakeOnTraffic: true,
			},
			enableWake: true,
			waker:      waker,
			want:       false,
		},
		{
			name:       "wake on traffic disabled returns false",
			route:      pausedRoute,
			enableWake: false,
			waker:      waker,
			want:       false,
		},
		{
			name:       "nil waker returns false",
			route:      pausedRoute,
			enableWake: true,
			waker:      nil,
			want:       false,
		},
		{
			name: "route without object key returns false",
			route: sandboxroute.Route{
				State:         sandboxstate.Paused,
				WakeOnTraffic: true,
			},
			enableWake: true,
			waker:      waker,
			want:       false,
		},
		{
			name:       "route wake on traffic true returns true",
			route:      pausedRoute,
			enableWake: true,
			waker:      waker,
			want:       true,
		},
		{
			// Sandbox A was deleted and recreated under the same name:
			// the registry still holds A's route (UID, WakeOnTraffic),
			// but the informer now holds B. The stale route must not
			// wake B.
			name: "stale route with mismatched UID returns false",
			route: sandboxroute.Route{
				Namespace:     "default",
				Name:          "sbx",
				UID:           types.UID("deleted-sandbox-uid"),
				State:         sandboxstate.Paused,
				WakeOnTraffic: true,
			},
			enableWake: true,
			waker:      waker,
			want:       false,
		},
		{
			name: "route pointing at absent sandbox returns false",
			route: sandboxroute.Route{
				Namespace:     "default",
				Name:          "gone",
				UID:           types.UID("gone-uid"),
				State:         sandboxstate.Paused,
				WakeOnTraffic: true,
			},
			enableWake: true,
			waker:      waker,
			want:       false,
		},
		{
			name: "route with empty UID returns false",
			route: sandboxroute.Route{
				Namespace:     "default",
				Name:          "sbx",
				State:         sandboxstate.Paused,
				WakeOnTraffic: true,
			},
			enableWake: true,
			waker:      waker,
			want:       false,
		},
		{
			name:       "rule without request matches wakes any request",
			route:      pausedRoute,
			enableWake: true,
			waker:      waker,
			headers:    map[string]string{"sec-fetch-mode": "websocket"},
			want:       true,
		},
		{
			name:       "matching request header returns true",
			route:      navOnlyRoute,
			enableWake: true,
			waker:      waker,
			headers:    map[string]string{"sec-fetch-mode": "navigate"},
			want:       true,
		},
		{
			// An SDK or webhook client has no Sec-Fetch-* headers and
			// wakes the sandbox through the second match instead.
			name:       "request satisfying another match returns true",
			route:      navOnlyRoute,
			enableWake: true,
			waker:      waker,
			headers:    map[string]string{"x-sandbox-wake": "true"},
			want:       true,
		},
		{
			// A page left open reconnects its WebSocket after the
			// sandbox pauses; that reconnect must not wake it.
			name:       "non-matching request header returns false",
			route:      navOnlyRoute,
			enableWake: true,
			waker:      waker,
			headers:    map[string]string{"sec-fetch-mode": "websocket"},
			want:       false,
		},
		{
			name:       "missing request header returns false",
			route:      navOnlyRoute,
			enableWake: true,
			waker:      waker,
			want:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.EnableWakeOnTraffic = tt.enableWake
			f := &sandboxFilter{config: cfg}
			header := newMockRequestHeaderMap()
			for k, v := range tt.headers {
				header.Set(k, v)
			}
			got := f.shouldWakeSandbox(tt.route, tt.waker, header)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestShouldWakeSandboxSpecFallback covers wake rules not yet reflected in the route registry.
func TestShouldWakeSandboxSpecFallback(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EnableWakeOnTraffic = true

	wakeRuleSpec := agentsv1alpha1.SandboxSpec{
		AutoPausePolicy: &agentsv1alpha1.AutoPausePolicy{
			Resume: &agentsv1alpha1.ResumePolicy{
				OnIngressTraffic: &agentsv1alpha1.IngressTrafficRule{},
			},
		},
	}

	t.Run("rule present returns true", func(t *testing.T) {
		sbx := &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "with-rule",
				Namespace: "default",
				UID:       types.UID("with-rule-uid"),
			},
			Spec: wakeRuleSpec,
		}
		cacheProvider, _, err := cachetest.NewTestCache(t, sbx)
		require.NoError(t, err)

		wake.InitWaker(cacheProvider)
		t.Cleanup(func() { wake.InitWaker(nil) })

		route := sandboxroute.Route{
			Namespace:     "default",
			Name:          "with-rule",
			UID:           types.UID("with-rule-uid"),
			State:         sandboxstate.Paused,
			WakeOnTraffic: false, // Force spec fallback
		}
		f := &sandboxFilter{config: cfg}
		assert.True(t, f.shouldWakeSandbox(route, wake.GetWaker(), newMockRequestHeaderMap()))
	})

	t.Run("rule absent returns false", func(t *testing.T) {
		sbx := &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "no-rule",
				Namespace: "default",
				UID:       types.UID("no-rule-uid"),
			},
		}
		cacheProvider, _, err := cachetest.NewTestCache(t, sbx)
		require.NoError(t, err)

		wake.InitWaker(cacheProvider)
		t.Cleanup(func() { wake.InitWaker(nil) })

		route := sandboxroute.Route{
			Namespace:     "default",
			Name:          "no-rule",
			UID:           types.UID("no-rule-uid"),
			State:         sandboxstate.Paused,
			WakeOnTraffic: false, // Force spec fallback
		}
		f := &sandboxFilter{config: cfg}
		assert.False(t, f.shouldWakeSandbox(route, wake.GetWaker(), newMockRequestHeaderMap()))
	})

	t.Run("rule present but stale route UID returns false", func(t *testing.T) {
		// The recreated sandbox B carries the wake rule, but the route
		// still references deleted sandbox A's UID. The UID fence must
		// reject the wake even though the spec check would pass.
		sbx := &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "recreated",
				Namespace: "default",
				UID:       types.UID("new-sandbox-uid"),
			},
			Spec: wakeRuleSpec,
		}
		cacheProvider, _, err := cachetest.NewTestCache(t, sbx)
		require.NoError(t, err)

		wake.InitWaker(cacheProvider)
		t.Cleanup(func() { wake.InitWaker(nil) })

		route := sandboxroute.Route{
			Namespace:     "default",
			Name:          "recreated",
			UID:           types.UID("deleted-sandbox-uid"),
			State:         sandboxstate.Paused,
			WakeOnTraffic: false, // Force spec fallback
		}
		f := &sandboxFilter{config: cfg}
		assert.False(t, f.shouldWakeSandbox(route, wake.GetWaker(), newMockRequestHeaderMap()))
	})
}

// Removing SessionService demultiplexing or flattening duplicate Session headers breaks these cases.
func TestSessionServiceRawSessionHeaders(t *testing.T) {
	for _, tt := range []struct {
		name   string
		values [][2]string
		want   int
	}{
		{"missing", nil, 503},
		{"empty", [][2]string{{"x-kruise-agent-session-id", ""}}, 503},
		{"duplicate", [][2]string{{"x-kruise-agent-session-id", "a"}, {"x-kruise-agent-session-id", "a"}}, 400},
		{"duplicate empty", [][2]string{{"x-kruise-agent-session-id", ""}, {"x-kruise-agent-session-id", "a"}}, 400},
		{"mixed case duplicate", [][2]string{{"X-Kruise-Agent-Session-ID", "a"}, {"x-kruise-agent-session-id", "a"}}, 400},
		{"comma", [][2]string{{"x-kruise-agent-session-id", "a,b"}}, 400},
		{"space", [][2]string{{"x-kruise-agent-session-id", " a"}}, 400},
		{"unicode", [][2]string{{"x-kruise-agent-session-id", "中"}}, 400},
		{"65", [][2]string{{"x-kruise-agent-session-id", strings.Repeat("a", 65)}}, 400},
		{"1", [][2]string{{"x-kruise-agent-session-id", "A"}}, 400},
		{"21", [][2]string{{"x-kruise-agent-session-id", strings.Repeat("Z", 21)}}, 400},
		{"22", [][2]string{{"x-kruise-agent-session-id", strings.Repeat("Z", 22)}}, 503},
		{"23", [][2]string{{"x-kruise-agent-session-id", strings.Repeat("Z", 23)}}, 400},
		{"64", [][2]string{{"x-kruise-agent-session-id", strings.Repeat("Z", 64)}}, 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			activateTestRegistry(useTestRegistry(t))
			cb := newMockFilterCallbackHandler()
			cb.decoderCallbacks.done = make(chan struct{}, 1)
			config := NewFilterConfig(DefaultConfig())
			config.servingService = serving.NewService()
			f := FilterFactory(config, cb)
			h := newHostHeader("svc-8080-550e8400-e29b-41d4-a716-446655440000.example.com")
			for _, kv := range tt.values {
				h.Add(kv[0], kv[1])
			}
			status := f.DecodeHeaders(h, true)
			if tt.want == 503 {
				require.Equal(t, api.Running, status)
			} else {
				require.Equal(t, api.LocalReply, status)
			}
			select {
			case <-cb.decoderCallbacks.done:
			case <-time.After(3 * time.Second):
				t.Fatal("no SessionService completion")
			}
			assert.Equal(t, tt.want, cb.decoderCallbacks.replyStatusCode)
			assert.Empty(t, cb.streamInfo.dynamicMetadata.data)
		})
	}
}
