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
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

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
	bytes.Buffer
	prependErr   error
	appendErr    error
	prependCalls int
	appendCalls  int
}

var _ api.BufferInstance = (*uploadTestBuffer)(nil)

func (b *uploadTestBuffer) Set(data []byte) error           { b.Reset(); _, err := b.Write(data); return err }
func (b *uploadTestBuffer) SetString(data string) error     { return b.Set([]byte(data)) }
func (b *uploadTestBuffer) AppendString(data string) error  { return b.Append([]byte(data)) }
func (b *uploadTestBuffer) PrependString(data string) error { return b.Prepend([]byte(data)) }
func (b *uploadTestBuffer) Drain(size int)                  { b.Next(size) }
func (b *uploadTestBuffer) Append(data []byte) error {
	b.appendCalls++
	if b.appendErr != nil {
		return b.appendErr
	}
	_, err := b.Write(data)
	return err
}
func (b *uploadTestBuffer) Prepend(data []byte) error {
	b.prependCalls++
	if b.prependErr != nil {
		return b.prependErr
	}
	old := append([]byte(nil), b.Bytes()...)
	b.Reset()
	if _, err := b.Write(data); err != nil {
		return err
	}
	_, err := b.Write(old)
	return err
}
func (b *uploadTestBuffer) WriteUint16(value uint16) error {
	return binary.Write(&b.Buffer, binary.LittleEndian, value)
}
func (b *uploadTestBuffer) WriteUint32(value uint32) error {
	return binary.Write(&b.Buffer, binary.LittleEndian, value)
}
func (b *uploadTestBuffer) WriteUint64(value uint64) error {
	return binary.Write(&b.Buffer, binary.LittleEndian, value)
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

			var body bytes.Buffer
			for index, chunk := range tt.chunks {
				buffer := &uploadTestBuffer{}
				require.NoError(t, buffer.Set(chunk))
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
				}
				require.Equal(t, expected, buffer.Bytes())
				_, err = body.Write(buffer.Bytes())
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
			contentType, _ := h.Get("content-type")
			mediaType, params, err := mime.ParseMediaType(contentType)
			require.NoError(t, err)
			require.Equal(t, "multipart/form-data", mediaType)
			reader := multipart.NewReader(&body, params["boundary"])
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
			require.Zero(t, empty.Len())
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
			buffer := &uploadTestBuffer{}
			require.NoError(t, buffer.SetString("archive"))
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
					buffer := &uploadTestBuffer{}
					require.NoError(t, buffer.SetString("unchanged"))
					require.Equal(t, api.Continue, f.DecodeData(buffer, false))
					require.Equal(t, api.Continue, f.DecodeTrailers(nil))
					require.Equal(t, "unchanged", buffer.String())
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
				require.Equal(t, api.Continue, f.DecodeHeaders(h, false))
			} else {
				require.Equal(t, api.Continue, f.DecodeHeaders(h, false))
			}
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

func TestBuildUploadForwardsBeforeEndOfStream(t *testing.T) {
	f, h, _, _ := uploadFilterFixture(t, false)
	require.Equal(t, api.Continue, f.DecodeHeaders(h, false))
	firstSeen := make(chan struct{})
	uploaded := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reader, err := r.MultipartReader()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		part, err := reader.NextPart()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		first := make([]byte, 1)
		if _, err := io.ReadFull(part, first); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		close(firstSeen)
		rest, err := io.ReadAll(part)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		uploaded <- append(first, rest...)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, reader)
	require.NoError(t, err)
	contentType, _ := h.Get("content-type")
	request.Header.Set("Content-Type", contentType)
	result := make(chan error, 1)
	go func() {
		response, err := server.Client().Do(request)
		if err == nil {
			if response.StatusCode != http.StatusOK {
				err = io.ErrUnexpectedEOF
			}
			if closeErr := response.Body.Close(); err == nil {
				err = closeErr
			}
		}
		result <- err
	}()
	first := &uploadTestBuffer{}
	require.NoError(t, first.Set(bytes.Repeat([]byte("a"), 16*1024)))
	require.Equal(t, api.Continue, f.DecodeData(first, false))
	_, err = writer.Write(first.Bytes())
	require.NoError(t, err)
	select {
	case <-firstSeen:
	case <-ctx.Done():
		t.Fatal("multipart reader did not receive the first chunk before upload EOF")
	}
	require.False(t, f.upload.finished)
	last := &uploadTestBuffer{}
	require.NoError(t, last.SetString("tail"))
	require.Equal(t, api.Continue, f.DecodeData(last, true))
	_, err = writer.Write(last.Bytes())
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("streaming upload did not complete")
	}
	select {
	case got := <-uploaded:
		require.Equal(t, append(bytes.Repeat([]byte("a"), 16*1024), []byte("tail")...), got)
	case <-ctx.Done():
		t.Fatal("streaming upload body was not received")
	}
}
