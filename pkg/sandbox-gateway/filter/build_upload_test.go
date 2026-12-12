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
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/envoyproxy/envoy/contrib/golang/common/go/api"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/openkruise/agents/pkg/sandbox-gateway/registry"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/utils"
)

type uploadTestBuffer struct {
	api.BufferInstance // Only Append and Prepend are exercised by the upload filter.
	data               []byte
	prependErr         error
	appendErr          error
	prependCalls       int
	appendCalls        int
}

func (b *uploadTestBuffer) Append(data []byte) error {
	b.appendCalls++
	if b.appendErr != nil {
		return b.appendErr
	}
	b.data = append(b.data, data...)
	return nil
}
func (b *uploadTestBuffer) Prepend(data []byte) error {
	b.prependCalls++
	if b.prependErr != nil {
		return b.prependErr
	}
	b.data = slices.Concat(data, b.data)
	return nil
}

func uploadFilterFixture(t *testing.T, customized bool) (*sandboxFilter, *mockRequestHeaderMapCustom, *mockFilterCallbackHandler, sandboxroute.Route) {
	t.Helper()
	route := sandboxroute.Route{
		ID: "opaque-build", Namespace: "team-a", Name: "build", UID: "sandbox-uid", ResourceVersion: "1",
		IP: "127.0.0.1", State: sandboxstate.Running, AccessToken: "private-runtime-token", TemplateBuild: true,
	}
	putTestRoute(t, useTestRegistry(t), route.ID, route)
	requestPath := "/files?build-upload=" + strings.Repeat("a", 64)
	if customized {
		requestPath = adapters.CustomPrefix + "/" + route.ID + "/" + strconv.Itoa(utils.RuntimePort) + requestPath
	}
	header := &mockRequestHeaderMapCustom{
		mockRequestHeaderMap: *newMockRequestHeaderMap(),
		hostValue:            strconv.Itoa(utils.RuntimePort) + "-" + route.ID + ".example.com", pathValue: requestPath,
	}
	header.SetMethod(http.MethodPut)
	header.Set(accessTokenHeader, route.AccessToken)
	cfg := DefaultConfig()
	f, callbacks := newTestFilterWithDeps(cfg, NewFilterConfig(cfg).Adapter, nil)
	return f, header, callbacks, route
}

func changeUploadQuery(t *testing.T, h *mockRequestHeaderMapCustom, change func(url.Values)) {
	t.Helper()
	endpoint, err := url.ParseRequestURI(h.Path())
	require.NoError(t, err)
	query, err := url.ParseQuery(endpoint.RawQuery)
	require.NoError(t, err)
	change(query)
	endpoint.RawQuery = query.Encode()
	h.pathValue = endpoint.String()
}

func TestBuildUploadUsesLocalAccessToken(t *testing.T) {
	f, h, cb, _ := uploadFilterFixture(t, false)
	require.Equal(t, api.Continue, f.DecodeHeaders(h, false))
	require.Equal(t, http.MethodPost, h.Method())
	require.NotEmpty(t, cb.streamInfo.dynamicMetadata.data)
}

func TestBuildUploadAuthorization(t *testing.T) {
	for _, tt := range []struct {
		name       string
		mutate     func(*testing.T, *mockRequestHeaderMapCustom, *sandboxroute.Route)
		code       int
		reason     string
		customized bool
	}{
		{name: "customized wrong runtime port", reason: "method_or_port", customized: true, mutate: func(_ *testing.T, h *mockRequestHeaderMapCustom, _ *sandboxroute.Route) {
			h.pathValue = strings.Replace(h.pathValue, "/"+strconv.Itoa(utils.RuntimePort)+"/", "/8080/", 1)
		}},
		{name: "wrong method", reason: "method_or_port", mutate: func(_ *testing.T, h *mockRequestHeaderMapCustom, _ *sandboxroute.Route) {
			h.SetMethod(http.MethodPost)
		}},
		{name: "wrong path", reason: "path", mutate: func(_ *testing.T, h *mockRequestHeaderMapCustom, _ *sandboxroute.Route) {
			h.pathValue = strings.Replace(h.pathValue, "/files?", "/other?", 1)
		}},
		{name: "escaped path", reason: "path", mutate: func(_ *testing.T, h *mockRequestHeaderMapCustom, _ *sandboxroute.Route) {
			h.pathValue = strings.Replace(h.pathValue, "/files?", "/%66iles?", 1)
		}},
		{name: "absolute URI", reason: "path", mutate: func(_ *testing.T, h *mockRequestHeaderMapCustom, _ *sandboxroute.Route) {
			h.pathValue = "http://example.com" + h.pathValue
		}},
		{name: "absolute URI without authority", reason: "path", mutate: func(_ *testing.T, h *mockRequestHeaderMapCustom, _ *sandboxroute.Route) {
			h.pathValue = "http:" + h.pathValue
		}},
		{name: "authority-like path", reason: "path", mutate: func(_ *testing.T, h *mockRequestHeaderMapCustom, _ *sandboxroute.Route) {
			h.pathValue = "//example.com" + h.pathValue
		}},
		{name: "missing runtime token", reason: "token", code: http.StatusUnauthorized, mutate: func(_ *testing.T, _ *mockRequestHeaderMapCustom, r *sandboxroute.Route) {
			r.AccessToken = ""
		}},
		{name: "missing hash", reason: "query", mutate: func(t *testing.T, h *mockRequestHeaderMapCustom, _ *sandboxroute.Route) {
			changeUploadQuery(t, h, func(q url.Values) { q.Del("build-upload") })
		}},
		{name: "invalid hash", reason: "hash", mutate: func(t *testing.T, h *mockRequestHeaderMapCustom, _ *sandboxroute.Route) {
			changeUploadQuery(t, h, func(q url.Values) { q.Set("build-upload", "../escape") })
		}},
		{name: "arbitrary path", reason: "query", mutate: func(t *testing.T, h *mockRequestHeaderMapCustom, _ *sandboxroute.Route) {
			changeUploadQuery(t, h, func(q url.Values) { q.Set("path", "/escape") })
		}},
		{name: "duplicate hash", reason: "query", mutate: func(_ *testing.T, h *mockRequestHeaderMapCustom, _ *sandboxroute.Route) {
			h.pathValue += "&build-upload=" + strings.Repeat("a", 64)
		}},
		{name: "gzip encoding", reason: "encoding", code: http.StatusUnsupportedMediaType, mutate: func(_ *testing.T, h *mockRequestHeaderMapCustom, _ *sandboxroute.Route) {
			h.Set("content-encoding", "gzip")
		}},
		{name: "empty encoding", reason: "encoding", code: http.StatusUnsupportedMediaType, mutate: func(_ *testing.T, h *mockRequestHeaderMapCustom, _ *sandboxroute.Route) {
			h.Set("content-encoding", "")
		}},
		{name: "multiple encodings", reason: "encoding", code: http.StatusUnsupportedMediaType, mutate: func(_ *testing.T, h *mockRequestHeaderMapCustom, _ *sandboxroute.Route) {
			h.Set("content-encoding", "identity")
			h.Add("content-encoding", "identity")
		}},
		{name: "API key without access token", reason: "token", code: http.StatusUnauthorized, mutate: func(_ *testing.T, h *mockRequestHeaderMapCustom, _ *sandboxroute.Route) {
			h.Del(accessTokenHeader)
			h.Set("x-api-key", "test-caller-key")
		}},
		{name: "another sandbox's access token", reason: "token", code: http.StatusUnauthorized, mutate: func(_ *testing.T, h *mockRequestHeaderMapCustom, _ *sandboxroute.Route) {
			h.Set(accessTokenHeader, "another-sandbox-token")
		}},
		{name: "duplicate access token", reason: "token", code: http.StatusUnauthorized, mutate: func(_ *testing.T, h *mockRequestHeaderMapCustom, route *sandboxroute.Route) {
			h.Add(accessTokenHeader, route.AccessToken)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, h, cb, route := uploadFilterFixture(t, tt.customized)
			tt.mutate(t, h, &route)
			route.ResourceVersion = "2"
			require.Equal(t, sandboxroute.EventResultApplied, registry.GetRegistry().Upsert(route).Result)
			require.Equal(t, api.LocalReply, f.DecodeHeaders(h, false))
			code := tt.code
			if code == 0 {
				code = http.StatusForbidden
			}
			require.Equal(t, code, cb.decoderCallbacks.replyStatusCode)
			require.Equal(t, "build_upload_rejected_"+tt.reason, cb.decoderCallbacks.replyDetails)
			require.Nil(t, f.upload)
			require.Empty(t, cb.streamInfo.dynamicMetadata.data)
			require.Zero(t, cb.clearRouteCalls)
			require.NotContains(t, cb.decoderCallbacks.replyBody, "test-caller-key")
			require.NotContains(t, cb.decoderCallbacks.replyBody, "private-runtime-token")
		})
	}
}

func TestBuildUploadMultipartStreams(t *testing.T) {
	for _, tt := range []struct {
		name        string
		chunks      [][]byte
		trailers    bool
		headersOnly bool
		customized  bool
		identity    bool
		mtls        bool
	}{
		{name: "single binary chunk", chunks: [][]byte{[]byte("archive\x00\xff\r\n")}},
		{name: "split chunks", chunks: [][]byte{[]byte("ar"), {}, []byte("chive")}, identity: true},
		{name: "trailers", chunks: [][]byte{[]byte("archive")}, trailers: true},
		{name: "trailers without data", trailers: true},
		{name: "headers-only empty upload", headersOnly: true},
		{name: "empty data upload", chunks: [][]byte{nil}},
		{name: "customized path with mTLS", chunks: [][]byte{[]byte("archive")}, customized: true, mtls: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, h, cb, route := uploadFilterFixture(t, tt.customized)
			f.config.EnableAuth = true
			f.config.EnableJWTAuth = true
			f.config.EnableRuntimeMTLS = tt.mtls
			f.config.TrafficAccessTokenHeader = "x-upload-traffic"
			route.RequireTrafficAuth = true
			route.ResourceVersion = "2"
			require.Equal(t, sandboxroute.EventResultApplied, registry.GetRegistry().Upsert(route).Result)
			h.Set("content-length", "7")
			h.Set("transfer-encoding", "chunked")
			h.Set("content-type", "application/gzip")
			h.Set("authorization", "Bearer client-credential")
			h.Set("x-api-key", "test-caller-key")
			h.Set(DefaultTrafficAccessTokenHeader, "default-client-jwt")
			h.Set(f.config.GetTrafficAccessTokenHeader(), "custom-client-jwt")
			if tt.identity {
				h.Set("content-encoding", "identity")
			}
			require.Equal(t, api.Continue, f.DecodeHeaders(h, tt.headersOnly))
			require.Equal(t, http.MethodPost, h.Method())
			require.NotNil(t, f.upload)
			endpoint, err := url.ParseRequestURI(h.Path())
			require.NoError(t, err)
			require.Equal(t, "/files", endpoint.Path)
			require.Equal(t, url.Values{"path": {sandboxtemplate.BlobPath(strings.Repeat("a", 64))}, "username": {"root"}}, endpoint.Query())
			require.NotContains(t, h.Path(), "signature")
			for _, key := range []string{"content-length", "transfer-encoding", "content-encoding", "x-api-key", DefaultTrafficAccessTokenHeader, f.config.GetTrafficAccessTokenHeader()} {
				require.Empty(t, h.Values(key), key)
			}
			require.Equal(t, []string{route.AccessToken}, h.Values(accessTokenHeader))
			require.Equal(t, []string{"Basic cm9vdDo="}, h.Values("authorization"))
			require.Equal(t, "127.0.0.1:"+strconv.Itoa(utils.RuntimePort), cb.streamInfo.dynamicMetadata.Get("envoy.lb.original_dst")["host"])
			if tt.mtls {
				require.Equal(t, true, cb.streamInfo.dynamicMetadata.Get(runtimeMTLSMetadataNamespace)[runtimeMTLSMetadataKey])
				require.Equal(t, 2, cb.clearRouteCalls)
			} else {
				require.Nil(t, cb.streamInfo.dynamicMetadata.Get(runtimeMTLSMetadataNamespace))
				require.Equal(t, 1, cb.clearRouteCalls)
			}

			contentType, _ := h.Get("content-type")
			mediaType, params, err := mime.ParseMediaType(contentType)
			require.NoError(t, err)
			require.Equal(t, "multipart/form-data", mediaType)
			boundary := params["boundary"]
			var body bytes.Buffer
			for index, chunk := range tt.chunks {
				buffer := &uploadTestBuffer{data: append([]byte(nil), chunk...)}
				end := index == len(tt.chunks)-1 && !tt.trailers
				require.Equal(t, api.Continue, f.DecodeData(buffer, end))
				expected := append([]byte(nil), chunk...)
				if index == 0 {
					expected = append(append([]byte(nil), f.upload.prefix...), expected...)
					require.Equal(t, 1, buffer.prependCalls)
				} else {
					require.Zero(t, buffer.prependCalls)
				}
				if end {
					expected = append(expected, f.upload.suffix...)
					require.Equal(t, 1, buffer.appendCalls)
				} else {
					require.Zero(t, buffer.appendCalls)
					require.False(t, f.upload.finished)
					if index == 0 && len(chunk) > 0 {
						// A receiver can read payload before the filter sees the end of the stream.
						reader := multipart.NewReader(bytes.NewReader(buffer.data), boundary)
						part, err := reader.NextPart()
						require.NoError(t, err)
						var first [1]byte
						_, err = io.ReadFull(part, first[:])
						require.NoError(t, err)
						require.Equal(t, chunk[0], first[0])
					}
				}
				require.Equal(t, expected, buffer.data)
				_, err = body.Write(buffer.data)
				require.NoError(t, err)
			}
			if tt.trailers {
				trailers := newMockRequestHeaderMap()
				trailers.Set("x-checksum", "unchanged")
				for _, name := range []string{"x-api-key", accessTokenHeader, "authorization", DefaultTrafficAccessTokenHeader, f.config.GetTrafficAccessTokenHeader(), "content-length", "transfer-encoding", "content-encoding", "content-type"} {
					trailers.Set(name, "caller-controlled")
				}
				require.Equal(t, api.Continue, f.DecodeTrailers(trailers))
				for _, name := range []string{"x-api-key", accessTokenHeader, "authorization", DefaultTrafficAccessTokenHeader, f.config.GetTrafficAccessTokenHeader(), "content-length", "transfer-encoding", "content-encoding", "content-type"} {
					require.Empty(t, trailers.Values(name), name)
				}
				require.Equal(t, api.Continue, f.DecodeTrailers(trailers))
				require.Equal(t, []string{"unchanged"}, trailers.Values("x-checksum"))
			}
			_, err = body.Write(cb.decoderCallbacks.addedData)
			require.NoError(t, err)
			if tt.trailers || tt.headersOnly {
				require.Equal(t, []bool{true}, cb.decoderCallbacks.addDataStreaming)
			} else {
				require.Empty(t, cb.decoderCallbacks.addDataStreaming)
			}
			require.Equal(t, 1, bytes.Count(body.Bytes(), f.upload.prefix))
			require.Equal(t, 1, bytes.Count(body.Bytes(), f.upload.suffix))
			reader := multipart.NewReader(&body, boundary)
			part, err := reader.NextPart()
			require.NoError(t, err)
			require.Equal(t, "file", part.FormName())
			require.Equal(t, strings.Repeat("a", 64)+".tar.gz", part.FileName())
			got, err := io.ReadAll(part)
			require.NoError(t, err)
			require.True(t, bytes.Equal(bytes.Join(tt.chunks, nil), got))
			_, err = reader.NextPart()
			require.ErrorIs(t, err, io.EOF)
			require.True(t, f.upload.finished)
			require.False(t, cb.decoderCallbacks.sendLocalReplyCalled)
			empty := &uploadTestBuffer{}
			require.Equal(t, api.Continue, f.DecodeData(empty, true))
			require.Empty(t, empty.data)
			require.Zero(t, empty.prependCalls)
			require.Zero(t, empty.appendCalls)
		})
	}
}

func TestBuildUploadBufferFailure(t *testing.T) {
	for _, tt := range []struct {
		name    string
		prepend bool
	}{
		{name: "prepend", prepend: true},
		{name: "append"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, h, cb, _ := uploadFilterFixture(t, false)
			require.Equal(t, api.Continue, f.DecodeHeaders(h, false))
			buffer := &uploadTestBuffer{data: []byte("archive")}
			if tt.prepend {
				buffer.prependErr = errors.New("prepend failed")
			} else {
				buffer.appendErr = errors.New("append failed")
			}
			require.Equal(t, api.LocalReply, f.DecodeData(buffer, true))
			require.Equal(t, http.StatusInternalServerError, cb.decoderCallbacks.replyStatusCode)
			require.Equal(t, "build_upload_rejected_buffer_"+tt.name, cb.decoderCallbacks.replyDetails)
			require.False(t, f.upload.finished)
			require.Empty(t, cb.decoderCallbacks.addedData)
			require.NotContains(t, cb.decoderCallbacks.replyBody, "private-runtime-token")
		})
	}
}

func TestBuildUploadStateAdmission(t *testing.T) {
	for _, state := range []string{sandboxstate.Creating, sandboxstate.Paused, sandboxstate.Dead} {
		t.Run(state, func(t *testing.T) {
			f, h, cb, route := uploadFilterFixture(t, false)
			route.State = state
			route.ResourceVersion = "2"
			require.Equal(t, sandboxroute.EventResultApplied, registry.GetRegistry().Upsert(route).Result)
			require.Equal(t, api.LocalReply, f.DecodeHeaders(h, true))
			require.Equal(t, http.StatusBadGateway, cb.decoderCallbacks.replyStatusCode)
			require.Equal(t, "sandbox_not_running", cb.decoderCallbacks.replyDetails)
			require.Empty(t, cb.decoderCallbacks.addedData)
			require.Empty(t, cb.streamInfo.dynamicMetadata.data)
		})
	}
}

func TestBuildUploadOrdinaryRequestsRemainUnchanged(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPost} {
		for _, customized := range []bool{false, true} {
			for _, enableAuth := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/custom=%t/auth=%t", method, customized, enableAuth), func(t *testing.T) {
					f, h, cb, route := uploadFilterFixture(t, customized)
					route.TemplateBuild = false
					route.ResourceVersion = "2"
					require.Equal(t, sandboxroute.EventResultApplied, registry.GetRegistry().Upsert(route).Result)
					f.config.EnableAuth = enableAuth
					h.pathValue = "/files?path=/normal&build-upload=ordinary-app-value"
					if customized {
						h.pathValue = adapters.CustomPrefix + "/" + route.ID + "/" + strconv.Itoa(utils.RuntimePort) + h.pathValue
					}
					h.SetMethod(method)
					h.Set(accessTokenHeader, route.AccessToken)
					h.Set("content-type", "ordinary")
					h.Set("content-length", "9")
					h.Set("transfer-encoding", "chunked")
					h.Set("authorization", "Bearer unchanged")
					h.Set(DefaultTrafficAccessTokenHeader, "unverified-client-token")
					require.Equal(t, api.Continue, f.DecodeHeaders(h, false))
					require.Nil(t, f.upload)
					require.Equal(t, method, h.Method())
					require.Equal(t, []string{"ordinary"}, h.Values("content-type"))
					require.Equal(t, []string{"9"}, h.Values("content-length"))
					require.Equal(t, []string{"chunked"}, h.Values("transfer-encoding"))
					require.Equal(t, []string{"Bearer unchanged"}, h.Values("authorization"))
					require.Equal(t, []string{"unverified-client-token"}, h.Values(DefaultTrafficAccessTokenHeader))
					require.Equal(t, "/files?path=/normal&build-upload=ordinary-app-value", h.Path())
					buffer := &uploadTestBuffer{data: []byte("unchanged")}
					require.Equal(t, api.Continue, f.DecodeData(buffer, false))
					require.Equal(t, api.Continue, f.DecodeTrailers(nil))
					require.Equal(t, "unchanged", string(buffer.data))
					require.Zero(t, buffer.prependCalls)
					require.Zero(t, buffer.appendCalls)
					require.Empty(t, cb.decoderCallbacks.addedData)
					require.Zero(t, cb.clearRouteCalls)
				})
			}
		}
	}
}

func TestBuildUploadLogsDoNotExposeCredentials(t *testing.T) {
	for _, tt := range []struct {
		name       string
		customized bool
		unmapped   bool
	}{
		{name: "native"},
		{name: "customized", customized: true},
		{name: "unmapped", unmapped: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			original := logger
			logger = zap.New(core)
			t.Cleanup(func() { logger = original })
			f, h, _, route := uploadFilterFixture(t, tt.customized)
			h.Set("x-api-key", "test-caller-key")
			h.Set(DefaultTrafficAccessTokenHeader, "sensitive-client-jwt")
			if tt.unmapped {
				h.hostValue = "localhost"
			}
			require.Equal(t, api.Continue, f.DecodeHeaders(h, false))
			require.Positive(t, logs.Len())
			for _, entry := range logs.All() {
				text := entry.Message + fmt.Sprint(entry.ContextMap())
				require.NotContains(t, text, "test-caller-key")
				require.NotContains(t, text, route.AccessToken)
				require.NotContains(t, text, "sensitive-client-jwt")
				require.NotContains(t, text, "signature=")
			}
		})
	}
}
