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
	"cmp"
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
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/templatebuild"
	"github.com/openkruise/agents/pkg/utils"
)

type uploadTestBuffer struct {
	api.BufferInstance // Only Append and Prepend are exercised by the upload filter.
	data               []byte
	prependErr         error
	appendErr          error
}

func (b *uploadTestBuffer) Append(data []byte) error {
	if b.appendErr != nil {
		return b.appendErr
	}
	b.data = append(b.data, data...)
	return nil
}

func (b *uploadTestBuffer) Prepend(data []byte) error {
	if b.prependErr != nil {
		return b.prependErr
	}
	b.data = slices.Concat(data, b.data)
	return nil
}

const (
	uploadRouteID      = "opaque-build"
	uploadRuntimeToken = "private-runtime-token"
)

func uploadFilterFixture(t *testing.T, customized bool) (*sandboxFilter, *mockRequestHeaderMapCustom, *mockFilterCallbackHandler, sandboxroute.Route) {
	t.Helper()
	route := sandboxroute.Route{
		ID: uploadRouteID, Namespace: "team-a", Name: "build", UID: "sandbox-uid", ResourceVersion: "1",
		IP: "127.0.0.1", State: sandboxstate.Running, AccessToken: uploadRuntimeToken, TemplateBuild: true,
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

func TestBuildUploadAuthorization(t *testing.T) {
	query := "build-upload=" + strings.Repeat("a", 64)
	path := "/files?" + query
	for _, tt := range []struct {
		name, reason            string
		path, method, state     string
		headers                 http.Header
		noRuntimeToken, allowed bool
		code                    int
	}{
		{name: "local access token", allowed: true},
		{name: "creating", state: sandboxstate.Creating, code: http.StatusBadGateway},
		{name: "paused", state: sandboxstate.Paused, code: http.StatusBadGateway},
		{name: "dead", state: sandboxstate.Dead, code: http.StatusBadGateway},
		{name: "wrong method", reason: "method", method: http.MethodPost},
		{name: "missing runtime token", reason: "token", code: http.StatusUnauthorized, noRuntimeToken: true},
		{name: "invalid hash", reason: "hash", path: "/files?build-upload=..%2Fescape"},
		{name: "percent-encoded hash", reason: "hash", path: "/files?build-upload=%61" + strings.Repeat("a", 63)},
		{name: "arbitrary path", reason: "hash", path: path + "&path=%2Fescape"},
		{name: "duplicate hash", reason: "hash", path: path + "&" + query},
		{name: "gzip encoding", reason: "encoding", code: http.StatusUnsupportedMediaType, headers: http.Header{"content-encoding": {"gzip"}}},
		{name: "empty encoding", reason: "encoding", code: http.StatusUnsupportedMediaType, headers: http.Header{"content-encoding": {""}}},
		{name: "multiple encodings", reason: "encoding", code: http.StatusUnsupportedMediaType, headers: http.Header{"content-encoding": {"identity", "identity"}}},
		{name: "API key without access token", reason: "token", code: http.StatusUnauthorized, headers: http.Header{accessTokenHeader: nil, "x-api-key": {"test-caller-key"}}},
		{name: "another sandbox's access token", reason: "token", code: http.StatusUnauthorized, headers: http.Header{accessTokenHeader: {"another-sandbox-token"}}},
		{name: "duplicate access token", reason: "token", code: http.StatusUnauthorized, headers: http.Header{accessTokenHeader: {uploadRuntimeToken, uploadRuntimeToken}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, h, cb, route := uploadFilterFixture(t, false)
			h.pathValue = cmp.Or(tt.path, path)
			h.SetMethod(cmp.Or(tt.method, http.MethodPut))
			for key, values := range tt.headers {
				h.Del(key)
				for _, value := range values {
					h.Add(key, value)
				}
			}
			route.State = cmp.Or(tt.state, route.State)
			if tt.noRuntimeToken {
				route.AccessToken = ""
			}
			route.ResourceVersion = "2"
			require.Equal(t, sandboxroute.EventResultApplied, registry.GetRegistry().Upsert(route).Result)
			status := f.DecodeHeaders(h, false)
			if tt.allowed {
				require.Equal(t, api.Continue, status)
				require.Equal(t, http.MethodPost, h.Method())
				require.NotEmpty(t, cb.streamInfo.dynamicMetadata.data)
				return
			}
			require.Equal(t, api.LocalReply, status)
			require.Equal(t, cmp.Or(tt.code, http.StatusForbidden), cb.decoderCallbacks.replyStatusCode)
			detail := "build_upload_rejected_" + tt.reason
			if tt.state != "" {
				detail = "sandbox_not_running"
			}
			require.Equal(t, detail, cb.decoderCallbacks.replyDetails)
			require.Empty(t, cb.decoderCallbacks.addedData)
			require.Nil(t, f.upload)
			require.Empty(t, cb.streamInfo.dynamicMetadata.data)
			require.Zero(t, cb.clearRouteCalls)
			require.NotContains(t, cb.decoderCallbacks.replyBody, "test-caller-key")
			require.NotContains(t, cb.decoderCallbacks.replyBody, uploadRuntimeToken)
		})
	}
}

func TestBuildWorkerOrdinaryRouting(t *testing.T) {
	for _, tt := range []struct {
		name, path, token string
		port              int
	}{
		{name: "ordinary runtime request", path: "/files?path=/tmp/file", port: utils.RuntimePort, token: uploadRuntimeToken},
		{name: "upload path on application port", path: "/files?build-upload=" + strings.Repeat("a", 64), port: 8080, token: uploadRuntimeToken},
		{name: "ordinary request with invalid token", path: "/health", port: 8080, token: "invalid"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, h, cb, route := uploadFilterFixture(t, true)
			f.config.EnableAuth = true
			h.pathValue = adapters.CustomPrefix + "/" + route.ID + "/" + strconv.Itoa(tt.port) + tt.path
			h.SetMethod(http.MethodPost)
			h.Set(accessTokenHeader, tt.token)
			status := f.DecodeHeaders(h, false)
			require.Nil(t, f.upload)
			if tt.token != uploadRuntimeToken {
				require.Equal(t, api.LocalReply, status)
				require.Equal(t, http.StatusUnauthorized, cb.decoderCallbacks.replyStatusCode)
				require.Empty(t, cb.streamInfo.dynamicMetadata.data)
				return
			}
			require.Equal(t, api.Continue, status)
			require.Equal(t, http.MethodPost, h.Method())
			require.Equal(t, tt.path, h.Path())
			require.Equal(t, route.IP+":"+strconv.Itoa(tt.port), cb.streamInfo.dynamicMetadata.data["envoy.lb.original_dst"]["host"])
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
			require.Equal(t, url.Values{"path": {templatebuild.BlobPath(strings.Repeat("a", 64))}, "username": {"root"}}, endpoint.Query())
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
				if index == 0 && !end && len(chunk) > 0 {
					// The receiver can already read payload before the last chunk.
					part, err := multipart.NewReader(bytes.NewReader(buffer.data), boundary).NextPart()
					require.NoError(t, err)
					first := make([]byte, len(chunk))
					_, err = io.ReadFull(part, first)
					require.NoError(t, err)
					require.Equal(t, chunk, first)
				}
				_, err = body.Write(buffer.data)
				require.NoError(t, err)
			}
			if tt.trailers {
				trailers := newMockRequestHeaderMap()
				trailers.Set("x-checksum", "unchanged")
				stripped := []string{"x-api-key", accessTokenHeader, "authorization", DefaultTrafficAccessTokenHeader, f.config.GetTrafficAccessTokenHeader(), "content-length", "transfer-encoding", "content-encoding", "content-type"}
				for _, name := range stripped {
					trailers.Set(name, "caller-controlled")
				}
				require.Equal(t, api.Continue, f.DecodeTrailers(trailers))
				for _, name := range stripped {
					require.Empty(t, trailers.Values(name), name)
				}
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
			require.False(t, cb.decoderCallbacks.sendLocalReplyCalled)
		})
	}
}

func TestBuildUploadBufferFailure(t *testing.T) {
	for _, stage := range []string{"prepend", "append"} {
		t.Run(stage, func(t *testing.T) {
			f, h, cb, _ := uploadFilterFixture(t, false)
			require.Equal(t, api.Continue, f.DecodeHeaders(h, false))
			buffer := &uploadTestBuffer{data: []byte("archive")}
			if stage == "prepend" {
				buffer.prependErr = errors.New("prepend failed")
			} else {
				buffer.appendErr = errors.New("append failed")
			}
			require.Equal(t, api.LocalReply, f.DecodeData(buffer, true))
			require.Equal(t, http.StatusInternalServerError, cb.decoderCallbacks.replyStatusCode)
			require.Equal(t, "build_upload_rejected_buffer_"+stage, cb.decoderCallbacks.replyDetails)
			require.Empty(t, cb.decoderCallbacks.addedData)
			require.NotContains(t, cb.decoderCallbacks.replyBody, uploadRuntimeToken)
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
					headers := map[string]string{
						"content-type": "ordinary", "content-length": "9", "transfer-encoding": "chunked",
						"authorization": "Bearer unchanged", DefaultTrafficAccessTokenHeader: "unverified-client-token",
					}
					for key, value := range headers {
						h.Set(key, value)
					}
					require.Equal(t, api.Continue, f.DecodeHeaders(h, false))
					require.Nil(t, f.upload)
					require.Equal(t, method, h.Method())
					for key, value := range headers {
						require.Equal(t, []string{value}, h.Values(key), key)
					}
					require.Equal(t, "/files?path=/normal&build-upload=ordinary-app-value", h.Path())
					buffer := &uploadTestBuffer{data: []byte("unchanged")}
					require.Equal(t, api.Continue, f.DecodeData(buffer, false))
					require.Equal(t, api.Continue, f.DecodeTrailers(newMockRequestHeaderMap()))
					require.Equal(t, "unchanged", string(buffer.data))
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
