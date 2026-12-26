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

package agentinit

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestControlBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		init   *InitRequest
		bad    bool
	}{
		{name: "valid status", status: 200, body: `{"state":"stopped"}`},
		{name: "invalid response", status: 200, body: `{`, bad: true},
		{name: "rejected action", status: 409, bad: true},
		{name: "invalid identity", init: &InitRequest{}, bad: true},
		{name: "oversized request", init: &InitRequest{LifecycleID: "life", EnvVars: map[string]string{"A": strings.Repeat("x", maxBody)}}, bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("/tmp", "agent-control-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.RemoveAll(dir); err != nil {
					t.Error(err)
				}
			})
			socket := filepath.Join(dir, "control.sock")
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				if _, err := io.WriteString(w, tc.body); err != nil {
					t.Error(err)
				}
			})}
			served := make(chan error, 1)
			go func() { served <- server.Serve(listener) }()
			t.Cleanup(func() {
				if err := server.Close(); err != nil {
					t.Error(err)
				}
				if err := <-served; !errors.Is(err, http.ErrServerClosed) {
					t.Error(err)
				}
			})
			action := actionStatus
			if tc.init != nil {
				action = actionInit
			}
			_, err = Control(t.Context(), socket, action, tc.init)
			if (err != nil) != tc.bad {
				t.Fatalf("Control error = %v", err)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Control(ctx, filepath.Join(t.TempDir(), "missing.sock"), actionStatus, nil); err == nil {
		t.Fatal("canceled request succeeded")
	}
}

func TestControlHandlerBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		canceled, closed bool
		status           int
	}{
		{name: "query rejected", path: "/status?extra=true", status: 404},
		{name: "invalid init", path: "/init", body: `{"revision":1}`, status: 400},
		{name: "invalid JSON", path: "/init", body: `{`, status: 400},
		{name: "closed service", path: "/stop", closed: true, status: 503},
		{name: "canceled request", path: "/stop", canceled: true, status: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commands := make(chan command)
			done := make(chan struct{})
			if tc.closed {
				close(done)
			}
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			if tc.canceled {
				ctx, cancel := context.WithCancel(req.Context())
				cancel()
				req = req.WithContext(ctx)
			}
			w := httptest.NewRecorder()
			controlHandler(commands, done).ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Fatalf("status %d, want %d", w.Code, tc.status)
			}
		})
	}
}

func TestListenControlOwnership(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "agent-control-owner-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	socket := filepath.Join(dir, "control.sock")
	_, cleanup, err := listenControl(socket)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := listenControl(socket); err == nil {
		t.Fatal("replaced live socket")
	}
	if err := os.Remove(socket); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(socket, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(socket); err != nil || string(data) != "replacement" {
		t.Fatal("cleanup removed unrelated replacement")
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := listenControl(filepath.Join(dir, "absent", "control.sock")); err == nil {
		t.Fatal("listen with absent parent succeeded")
	}
}
