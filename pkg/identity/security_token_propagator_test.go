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

package identity

import (
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/identity/identityapi"
	"github.com/openkruise/agents/pkg/identity/issuerclient"
	agentsruntime "github.com/openkruise/agents/pkg/utils/runtime"
	"github.com/openkruise/agents/proto/envd/process"
	"github.com/openkruise/agents/proto/envd/process/processconnect"
)

func TestRegisterSecurityTokenPropagator(t *testing.T) {
	// Save and restore the global slice.
	saved := securityTokenPropagators
	defer func() { securityTokenPropagators = saved }()
	securityTokenPropagators = nil

	assert.Equal(t, 0, SecurityTokenPropagatorCount())

	// Register first propagator.
	RegisterSecurityTokenPropagator(func(_ context.Context, _ *agentsv1alpha1.Sandbox, _ *TokenResponse,
		_ ...agentsruntime.Option) error {
		return nil
	})
	assert.Equal(t, 1, SecurityTokenPropagatorCount())

	// Register second propagator.
	RegisterSecurityTokenPropagator(func(_ context.Context, _ *agentsv1alpha1.Sandbox, _ *TokenResponse,
		_ ...agentsruntime.Option) error {
		return fmt.Errorf("err")
	})
	assert.Equal(t, 2, SecurityTokenPropagatorCount())
}

func TestSecurityTokenPropagatorCount_Empty(t *testing.T) {
	saved := securityTokenPropagators
	defer func() { securityTokenPropagators = saved }()
	securityTokenPropagators = nil

	assert.Equal(t, 0, SecurityTokenPropagatorCount())
}

func TestAgentTokenDeliveryTransport(t *testing.T) {
	saved := provider
	RegisterAgentTokenIssuer(&issuerclient.Client{})
	t.Cleanup(func() { RegisterProvider(saved) })

	tests := []struct {
		name          string
		tls           bool
		missingBundle bool
		omitOptions   bool
		invalidCA     bool
		redirect      bool
		emptyToken    bool
		wantErr       bool
		wantProcesses int32
		wantUploads   int32
	}{
		{name: "既有 HTTP envd", wantProcesses: 2, wantUploads: 1},
		{name: "仅服务端认证的 TLS", tls: true, wantProcesses: 2, wantUploads: 1},
		{name: "声明 TLS 但无证书配置", tls: true, missingBundle: true, wantErr: true},
		{name: "声明 TLS 但调用者遗漏传输选项", tls: true, omitOptions: true, wantErr: true},
		{name: "无效 CA 不降级", tls: true, invalidCA: true, wantErr: true},
		{name: "HTTP 上传不跟随重定向", redirect: true, wantErr: true, wantProcesses: 2, wantUploads: 1},
		{name: "TLS 上传不跟随重定向", tls: true, redirect: true, wantErr: true, wantProcesses: 2, wantUploads: 1},
		{name: "空 Token 不投递", emptyToken: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var processes, uploads, redirected atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				redirected.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(target.Close)

			mux := http.NewServeMux()
			mux.Handle(processconnect.ProcessStartProcedure, connect.NewServerStreamHandler(
				processconnect.ProcessStartProcedure,
				func(_ context.Context, req *connect.Request[process.StartRequest], stream *connect.ServerStream[process.StartResponse]) error {
					processes.Add(1)
					assert.Equal(t, "Basic cm9vdDo=", req.Header().Get("Authorization"))
					assert.Equal(t, "/bin/sh", req.Msg.Process.Cmd)
					if assert.Len(t, req.Msg.Process.Args, 6) {
						assert.Equal(t, identityapi.AgentTokenFile, req.Msg.Process.Args[5])
						assert.Equal(t, path.Dir(identityapi.AgentTokenFile), path.Dir(req.Msg.Process.Args[4]))
					}
					return stream.Send(&process.StartResponse{Event: &process.ProcessEvent{
						Event: &process.ProcessEvent_End{End: &process.ProcessEvent_EndEvent{Exited: true}},
					}})
				},
			))
			mux.HandleFunc("/files", func(w http.ResponseWriter, r *http.Request) {
				uploads.Add(1)
				assert.Equal(t, "Basic cm9vdDo=", r.Header.Get("Authorization"))
				assert.Equal(t, "root", r.URL.Query().Get("username"))
				assert.Equal(t, path.Dir(identityapi.AgentTokenFile), path.Dir(r.URL.Query().Get("path")))
				reader, err := r.MultipartReader()
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				part, err := reader.NextPart()
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				content, err := io.ReadAll(part)
				assert.NoError(t, err)
				assert.Equal(t, "test-agent-token", string(content))
				if tt.redirect {
					http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
					return
				}
				w.WriteHeader(http.StatusOK)
			})
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tt.tls, r.TLS != nil)
				if r.TLS != nil {
					assert.Empty(t, r.TLS.PeerCertificates)
				}
				mux.ServeHTTP(w, r)
			}))
			if tt.tls {
				server.StartTLS()
			} else {
				server.Start()
			}
			t.Cleanup(server.Close)

			sbx := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
				Name: "delivery", Namespace: "default", Annotations: map[string]string{
					AnnotationAgentName: "web-agent", agentsv1alpha1.AnnotationRuntimeURL: server.URL,
				},
			}}
			var bundle *agentsruntime.TLSBundle
			if tt.tls {
				host, port, err := net.SplitHostPort(server.Listener.Addr().String())
				require.NoError(t, err)
				sbx.Status.PodInfo.PodIP = host
				sbx.Annotations[agentsv1alpha1.AnnotationRuntimeTLSPort] = port
				bundle = &agentsruntime.TLSBundle{CABundle: pem.EncodeToMemory(&pem.Block{
					Type: "CERTIFICATE", Bytes: server.Certificate().Raw,
				})}
				if tt.invalidCA {
					bundle.CABundle = []byte("invalid CA")
				}
				if tt.missingBundle {
					bundle = nil
				}
			}
			opts, err := agentsruntime.TransportOptionsFor(sbx, bundle)
			if tt.missingBundle {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				if tt.tls {
					opts = append(opts, agentsruntime.WithAuthority("example.com"))
				}
				if tt.omitOptions {
					opts = nil
				}
				resp := &TokenResponse{AccessToken: "test-agent-token"}
				if tt.emptyToken {
					resp.AccessToken = ""
				}
				err = PropagateSandboxToken(t.Context(), sbx, resp, opts...)
				if tt.wantErr {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
			}
			assert.Equal(t, tt.wantProcesses, processes.Load())
			assert.Equal(t, tt.wantUploads, uploads.Load())
			assert.Zero(t, redirected.Load())
		})
	}
}
