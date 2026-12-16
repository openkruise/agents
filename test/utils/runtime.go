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

package utils

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"k8s.io/klog/v2"

	"github.com/openkruise/agents/pkg/utils/runtime"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
	"github.com/openkruise/agents/proto/envd/process"
	"github.com/openkruise/agents/proto/envd/process/processconnect"
)

// NewInitRecorder serves POST /init and returns a snapshot function safe for
// concurrent probes. A nil onInit returns 204 without changing backend state.
func NewInitRecorder(t *testing.T, onInit func(context.Context) int) (url string, requests func() []runtimeconfig.InitRuntimeOptions) {
	t.Helper()
	var mu sync.Mutex
	var received []runtimeconfig.InitRuntimeOptions
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/init" {
			t.Error("unexpected runtime endpoint")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var opts runtimeconfig.InitRuntimeOptions
		if err := json.NewDecoder(r.Body).Decode(&opts); err != nil {
			t.Errorf("decode runtime init: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		received = append(received, opts)
		mu.Unlock()
		status := http.StatusNoContent
		if onInit != nil {
			status = onInit(r.Context())
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	return server.URL, func() []runtimeconfig.InitRuntimeOptions {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(received)
	}
}

type TestRuntimeServerOptions struct {
	RunCommandResult      runtime.RunCommandResult
	RunCommandImmediately bool
	RunCommandError       *string
	InitErrCode           int
	// InitBlockUntilCanceled makes /init hold the request until the caller's
	// context is done, so tests can observe cancellation propagation.
	InitBlockUntilCanceled bool
}

func NewTestRuntimeServer(opts TestRuntimeServerOptions) *httptest.Server {
	testResponses := []process.StartResponse{
		{
			Event: &process.ProcessEvent{
				Event: &process.ProcessEvent_Start{
					Start: &process.ProcessEvent_StartEvent{
						Pid: opts.RunCommandResult.PID,
					},
				},
			},
		},
	}

	for _, stdout := range opts.RunCommandResult.Stdout {
		testResponses = append(testResponses, process.StartResponse{
			Event: &process.ProcessEvent{
				Event: &process.ProcessEvent_Data{
					Data: &process.ProcessEvent_DataEvent{
						Output: &process.ProcessEvent_DataEvent_Stdout{
							Stdout: []byte(stdout),
						},
					},
				},
			},
		})
	}

	for _, stderr := range opts.RunCommandResult.Stderr {
		testResponses = append(testResponses,
			process.StartResponse{
				Event: &process.ProcessEvent{
					Event: &process.ProcessEvent_Keepalive{},
				},
			}, process.StartResponse{
				Event: &process.ProcessEvent{
					Event: &process.ProcessEvent_Data{
						Data: &process.ProcessEvent_DataEvent{
							Output: &process.ProcessEvent_DataEvent_Stderr{
								Stderr: []byte(stderr),
							},
						},
					},
				},
			})
	}

	testResponses = append(testResponses, process.StartResponse{
		Event: &process.ProcessEvent{
			Event: &process.ProcessEvent_End{
				End: &process.ProcessEvent_EndEvent{
					ExitCode: opts.RunCommandResult.ExitCode,
					Exited:   opts.RunCommandResult.Exited,
					Error:    opts.RunCommandError,
				},
			},
		},
	})

	service := &TestProcessService{
		responses:   testResponses,
		immediately: opts.RunCommandImmediately,
		accessToken: runtime.AccessToken,
	}
	mux := http.NewServeMux()
	grpcPath, handler := processconnect.NewProcessHandler(service)
	mux.Handle(grpcPath, handler)
	handleInit := func(w http.ResponseWriter, r *http.Request) {
		if opts.InitBlockUntilCanceled {
			// Drain the body first: net/http only starts watching for client
			// disconnects once the body is consumed, so blocking before this
			// would never observe the caller's cancellation.
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
			return
		}
		writeResponse := func(code int, body any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			if body == nil {
				return
			}
			if err := json.NewEncoder(w).Encode(body); err != nil {
				klog.ErrorS(err, "failed to encode test runtime init response")
			}
		}
		writeError := func(code int, message string) {
			writeResponse(code, struct {
				Code    int    `json:"code"`
				Message string `json:"message,omitempty"`
			}{Code: code, Message: message})
		}
		if opts.InitErrCode > 300 {
			writeError(opts.InitErrCode, "")
			return
		}
		var initRequest struct {
			AccessToken string `json:"accessToken"`
		}
		if decodeErr := json.NewDecoder(r.Body).Decode(&initRequest); decodeErr != nil && !errors.Is(decodeErr, io.EOF) {
			writeError(http.StatusBadRequest, decodeErr.Error())
			return
		}
		if initRequest.AccessToken != "" {
			service.SetAccessToken(initRequest.AccessToken)
		}
		writeResponse(http.StatusNoContent, nil)
	}
	mux.HandleFunc("POST /init", handleInit)
	mux.HandleFunc("POST /init/", handleInit)
	return httptest.NewServer(mux)
}

type TestProcessService struct {
	responses   []process.StartResponse
	immediately bool
	mu          sync.RWMutex
	accessToken string
}

func (s *TestProcessService) SetAccessToken(accessToken string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accessToken = accessToken
}

func (s *TestProcessService) GetAccessToken() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.accessToken
}

func (s *TestProcessService) List(context.Context, *connect.Request[process.ListRequest]) (*connect.Response[process.ListResponse], error) {
	return connect.NewResponse(&process.ListResponse{}), nil
}

func (s *TestProcessService) Connect(context.Context, *connect.Request[process.ConnectRequest], *connect.ServerStream[process.ConnectResponse]) error {
	return nil
}

func (s *TestProcessService) Start(_ context.Context, req *connect.Request[process.StartRequest], stream *connect.ServerStream[process.StartResponse]) error {
	if req.Header().Get("X-Access-Token") != s.GetAccessToken() {
		return connect.NewError(connect.CodeUnauthenticated, nil)
	}
	start := time.Now()
	for i := range s.responses[:len(s.responses)-1] {
		if err := stream.Send(&s.responses[i]); err != nil {
			return err
		}
	}
	if !s.immediately {
		time.Sleep(500 * time.Millisecond)
	}
	if err := stream.Send(&s.responses[len(s.responses)-1]); err != nil {
		return err
	}
	klog.InfoS("all messages are sent", "duration", time.Since(start))
	return nil
}

func (s *TestProcessService) Update(context.Context, *connect.Request[process.UpdateRequest]) (*connect.Response[process.UpdateResponse], error) {
	return connect.NewResponse(&process.UpdateResponse{}), nil
}

func (s *TestProcessService) StreamInput(context.Context, *connect.ClientStream[process.StreamInputRequest]) (*connect.Response[process.StreamInputResponse], error) {
	return connect.NewResponse(&process.StreamInputResponse{}), nil
}

func (s *TestProcessService) SendInput(context.Context, *connect.Request[process.SendInputRequest]) (*connect.Response[process.SendInputResponse], error) {
	return connect.NewResponse(&process.SendInputResponse{}), nil
}

func (s *TestProcessService) SendSignal(context.Context, *connect.Request[process.SendSignalRequest]) (*connect.Response[process.SendSignalResponse], error) {
	return connect.NewResponse(&process.SendSignalResponse{}), nil
}
