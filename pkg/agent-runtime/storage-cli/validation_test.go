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

package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/golang/protobuf/proto"

	"github.com/openkruise/agents/pkg/agent-runtime/mountpath"
	"github.com/openkruise/agents/pkg/agent-runtime/storage-cli/link"
	"github.com/openkruise/agents/pkg/agent-runtime/storage-cli/storage"
)

// TestOpenSourceSourceHygiene guards source comments, private references, and the
// single-entrypoint layout. It complements, but does not replace, secret scanning.
func TestOpenSourceSourceHygiene(t *testing.T) {
	root := filepath.Clean(".")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); os.IsNotExist(err) {
		t.Skip("standalone source-tree checks do not apply after integration")
	} else if err != nil {
		t.Fatal(err)
	}
	privateReference := regexp.MustCompile(`LTAI[[:alnum:]]{12,}|AKIA[A-Z0-9]{16}|-----BEGIN (RSA |EC |OPENSSH )?PRIVATE KEY-----`)
	privateHosts := []string{
		strings.Join([]string{"alibaba", "inc.com"}, "-"),
		strings.Join([]string{"aliyuque", "antfin", "com"}, "."),
		strings.Join([]string{"csi", "alibabacloud", "com"}, "."),
		strings.Join([]string{"aliyuncs", "com"}, "."),
	}
	mainCount := 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if path != root && (strings.HasPrefix(entry.Name(), ".") || entry.Name() == "bin") {
				return filepath.SkipDir
			}
			return nil
		}
		isGo := filepath.Ext(path) == ".go"
		isVendor := strings.HasPrefix(path, filepath.Join(root, "vendor")+string(filepath.Separator))
		if !isGo && (isVendor || (filepath.Ext(path) != ".md" && entry.Name() != "go.mod" && entry.Name() != "Dockerfile" && entry.Name() != "Makefile")) {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !isVendor {
			if privateReference.Match(data) {
				t.Errorf("possible credential in source file %s", path)
			}
			for _, host := range privateHosts {
				if bytes.Contains(data, []byte(host)) {
					t.Errorf("private reference in source file %s", path)
				}
			}
		}
		if !isGo {
			return nil
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), path, data, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, group := range parsed.Comments {
			for _, comment := range group.List {
				for _, r := range comment.Text {
					if unicode.Is(unicode.Han, r) {
						t.Errorf("non-English comment in %s", path)
						break
					}
				}
			}
		}
		if !isVendor {
			for _, declaration := range parsed.Decls {
				if function, ok := declaration.(*ast.FuncDecl); ok && function.Recv == nil && function.Name.Name == "main" {
					mainCount++
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if mainCount != 1 {
		t.Fatalf("application entrypoint count = %d, want 1", mainCount)
	}
}

func TestReadMountRequest(t *testing.T) {
	t.Setenv("POD_UID", "example-pod-uid")
	raw, err := proto.Marshal(&csi.NodePublishVolumeRequest{
		TargetPath: "/workspace/data",
		Secrets:    map[string]string{"akSecret": "example-secret-not-a-credential"},
	})
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(raw)
	fileName := filepath.Join(t.TempDir(), "request.b64")
	if err := os.WriteFile(fileName, []byte(encoded+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, value, fileName, input string
		wantErr                      bool
	}{
		{name: "legacy flag", value: encoded},
		{name: "stdin", value: "-", input: encoded + "\n"},
		{name: "file", fileName: fileName},
		{name: "missing config", wantErr: true},
		{name: "mutually exclusive", value: encoded, fileName: fileName, wantErr: true},
		{name: "unreadable file", fileName: fileName + ".missing", wantErr: true},
		{name: "invalid base64", value: "example-private-payload?", wantErr: true},
		{name: "invalid protobuf", value: base64.StdEncoding.EncodeToString([]byte{0xff}), wantErr: true},
		{name: "oversized flag", value: strings.Repeat("A", maxEncodedConfigSize+1), wantErr: true},
		{name: "oversized stdin", value: "-", input: strings.Repeat("A", maxEncodedConfigSize+1), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := readMountRequest(tt.value, tt.fileName, strings.NewReader(tt.input))
			if (err != nil) != tt.wantErr {
				t.Fatalf("readMountRequest error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				for _, private := range []string{encoded, "example-private-payload", "example-secret-not-a-credential"} {
					if strings.Contains(err.Error(), private) {
						t.Fatalf("configuration data leaked in error: %v", err)
					}
				}
				return
			}
			if req.TargetPath != "/workspace/data" || req.VolumeContext["csi.storage.k8s.io/pod.uid"] != "example-pod-uid" {
				t.Fatalf("unexpected decoded request metadata")
			}
			if req.Secrets["akSecret"] != "example-secret-not-a-credential" {
				t.Fatal("credential transport changed the request")
			}
		})
	}
}

func TestValidateGeneralParams(t *testing.T) {
	tests := []struct {
		name    string
		csiReq  *csi.NodePublishVolumeRequest
		wantErr bool
	}{
		{
			name: "valid request with pod uid",
			csiReq: &csi.NodePublishVolumeRequest{
				VolumeContext: map[string]string{
					"csi.storage.k8s.io/pod.uid": "test-pod-uid",
				},
			},
			wantErr: false,
		},
		{
			name: "request without pod uid",
			csiReq: &csi.NodePublishVolumeRequest{
				VolumeContext: map[string]string{
					"csi.storage.k8s.io/pod.uid": "",
				},
			},
			wantErr: true,
		},
		{
			name: "request without pod uid key",
			csiReq: &csi.NodePublishVolumeRequest{
				VolumeContext: map[string]string{},
			},
			wantErr: true,
		},
		{
			name:    "nil volume context",
			csiReq:  &csi.NodePublishVolumeRequest{},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateGeneralParams(tt.csiReq)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateGeneralParams() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// TestNoBuiltinDrivers guards the open-source contract that this binary ships
// without vendor-specific driver registrations. Deployments register their
// providers through storage.Register from their own packages.
func TestNoBuiltinDrivers(t *testing.T) {
	if drivers := storage.Drivers(); len(drivers) != 0 {
		t.Fatalf("open-source binary must ship without built-in drivers, found: %v", drivers)
	}
}

func TestBindMountExitCode(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{name: "success", want: 0},
		{name: "unclassified failure keeps legacy code", err: errors.New("unexpected failure"), want: 1},
		{name: "permanent failure", err: link.ErrBindMountPermanentFailure, want: storageCLIExitPermanent},
		{name: "wrapped permanent failure", err: errors.Join(errors.New("context"), link.ErrBindMountPermanentFailure), want: storageCLIExitPermanent},
		{name: "target not ready", err: link.ErrBindMountTargetNotReady, want: storageCLIExitTargetNotReady},
		{name: "wrapped target not ready", err: errors.Join(errors.New("context"), link.ErrBindMountTargetNotReady), want: storageCLIExitTargetNotReady},
		// The specific code takes precedence over the umbrella: specific sentinels
		// are produced already wrapped with ErrBindMountPermanentFailure, and the
		// order decides whether the caller sees exit 4/5 or falls back to the plain exit 2.
		{
			name: "permission failure takes precedence over the umbrella code",
			err:  fmt.Errorf("%w: %w: failed to bind mount", link.ErrBindMountPermission, link.ErrBindMountPermanentFailure),
			want: storageCLIExitPermission,
		},
		{
			name: "unsupported failure takes precedence over the umbrella code",
			err:  fmt.Errorf("%w: %w: kernel lacks mount_setattr", link.ErrBindMountUnsupported, link.ErrBindMountPermanentFailure),
			want: storageCLIExitUnsupported,
		},
		{
			name: "invalid path takes precedence over the umbrella code",
			err:  fmt.Errorf("%w: %w: target is a symlink, not a mounted directory", link.ErrBindMountInvalidPath, link.ErrBindMountPermanentFailure),
			want: storageCLIExitInvalidPath,
		},
		{name: "unsafe mount path", err: mountpath.ErrUnsafeMountPath, want: mountpath.UnsafePathExitCode},
		{name: "wrapped unsafe mount path", err: errors.Join(errors.New("context"), mountpath.ErrUnsafeMountPath), want: mountpath.UnsafePathExitCode},
		// Exit 64 takes precedence when a permanent-failure sentinel is also wrapped.
		{name: "unsafe path takes precedence over permanent failure",
			err:  fmt.Errorf("%w: %w", link.ErrBindMountPermanentFailure, mountpath.ErrUnsafeMountPath),
			want: mountpath.UnsafePathExitCode},
		// An unverifiable environment must not be mapped to permanent-failure exit 2.
		{name: "mount path unverifiable stays unclassified",
			err:  fmt.Errorf("%w: failed to resolve protected directories: getwd: no such file", mountpath.ErrMountPathUnverifiable),
			want: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := bindMountExitCode(tt.err); got != tt.want {
				t.Fatalf("bindMountExitCode() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestMountPathExitCode(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{name: "success", want: 0},
		{name: "unsafe mount path", err: mountpath.ErrUnsafeMountPath, want: mountpath.UnsafePathExitCode},
		{name: "wrapped unsafe mount path", err: errors.Join(errors.New("context"), mountpath.ErrUnsafeMountPath), want: mountpath.UnsafePathExitCode},
		{name: "unverifiable environment", err: mountpath.ErrMountPathUnverifiable, want: 1},
		{name: "unclassified failure", err: errors.New("unexpected failure"), want: 1},
		// The symlink structured classification is not wired into exit codes yet:
		// downstream currently handles it as text plus an unclassified probe, and
		// switching to exit 2 would terminalize mounts that should be retried, a
		// risk that outweighs the benefit.
		{name: "permanent symlink failure keeps legacy code",
			err:  fmt.Errorf("cannot create symlink: directory is not empty: /data: %w", link.ErrSymlinkPermanent),
			want: 1},
		{name: "symlink target not ready keeps legacy code",
			err:  fmt.Errorf("target does not exist: /data: %w", link.ErrSymlinkTargetNotReady),
			want: 1},
		// The publish confirmation found the parent path replaced during the operation: an unclassified error, kept at exit 1 for the caller to retry; no new exit code.
		{name: "symlink publication confirmation failure stays retryable",
			err:  errors.New("requested symlink parent /data no longer refers to the pinned directory while publishing"),
			want: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := mountPathExitCode(tt.err); got != tt.want {
				t.Fatalf("mountPathExitCode() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestFail(t *testing.T) {
	tests := []struct {
		name   string
		format string
		args   []any
		expect string
	}{
		{
			name:   "a reason without a newline gets one",
			format: "Validate general params failed: %v",
			args:   []any{errors.New("mount path is required")},
			expect: "Validate general params failed: mount path is required\n",
		},
		{
			name:   "a mount helper's output already ends in one and stays as it is",
			format: "Failed to attach with linkMode %s: %v",
			args:   []any{"symlink", errors.New("fuse helper exited: exit status 234\n")},
			expect: "Failed to attach with linkMode symlink: fuse helper exited: exit status 234\n",
		},
		{
			name:   "a format carrying its own newline is not doubled",
			format: "%v",
			args:   []any{errors.New("fuse helper exited: exit status 234\n")},
			expect: "fuse helper exited: exit status 234\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			restore := failOut
			failOut = &buf
			defer func() { failOut = restore }()

			fail(tt.format, tt.args...)

			if got := buf.String(); got != tt.expect {
				t.Fatalf("fail() wrote %q, want %q", got, tt.expect)
			}
			if strings.Contains(buf.String(), "\n\n") {
				t.Fatalf("fail() opened a blank line inside the message: %q", buf.String())
			}
		})
	}
}

// The caller shows this stream to whoever asked for the mount, so a source line
// would read as part of the reason and a timestamp would make every attempt
// unique, costing the event aggregation that collapses a repeating failure.
func TestFailCarriesNoLogFraming(t *testing.T) {
	var buf bytes.Buffer
	restore := failOut
	failOut = &buf
	defer func() { failOut = restore }()

	fail("identity provider returned %d", 500)

	got := buf.String()
	if got != "identity provider returned 500\n" {
		t.Fatalf("fail() wrote %q, want the reason alone", got)
	}
	for _, framing := range []string{"main.go", ".go:", "20"} {
		if strings.Contains(got, framing) {
			t.Fatalf("fail() leaked log framing %q into the reason: %q", framing, got)
		}
	}
}
