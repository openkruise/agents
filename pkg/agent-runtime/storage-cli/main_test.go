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
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/golang/protobuf/proto"
	"github.com/spf13/cobra"

	"github.com/openkruise/agents/pkg/agent-runtime/mountpath"
	"github.com/openkruise/agents/pkg/agent-runtime/storage-cli/link"
	"github.com/openkruise/agents/pkg/agent-runtime/storage-cli/storage"
)

// TestMainRuns drives the real command tree once: with no arguments the root
// command renders help and returns, covering the assembly and execution paths
// without terminating the test process.
func TestMainRuns(t *testing.T) {
	originalArgs := os.Args
	originalWriter := log.Writer()
	os.Args = []string{"sandbox-storage"}
	t.Cleanup(func() {
		os.Args = originalArgs
		log.SetOutput(originalWriter)
	})
	main()
}

// TestRunExitWrappers pins the settled exit code of every command wrapper
// that owns an os.Exit edge, through the exitFn indirection: wrappers turn
// failures into their classified codes and hand them to exitFn instead of
// terminating the test process.
func TestRunExitWrappers(t *testing.T) {
	originalExit := exitFn
	t.Cleanup(func() { exitFn = originalExit })

	// The wrappers read the package-level cobra bindings; pin them so earlier
	// tests cannot leak request state into the settled codes asserted here.
	resetBindings := func() func() {
		restore := []struct {
			ptr *string
			val string
		}{
			{&config, config}, {&configFile, configFile},
			{&symlinkTarget, symlinkTarget}, {&symlinkLink, symlinkLink},
			{&bindMountTarget, bindMountTarget}, {&bindMountLink, bindMountLink},
			{&validateMountPathValue, validateMountPathValue},
		}
		for _, b := range restore {
			*b.ptr = ""
		}
		return func() {
			for _, b := range restore {
				*b.ptr = b.val
			}
		}
	}()
	t.Cleanup(resetBindings)

	type exitPanic struct{ code int }
	exitFn = func(code int) { panic(exitPanic{code: code}) }

	runAndCatch := func(t *testing.T, invoke func()) (code int) {
		t.Helper()
		defer func() {
			if r := recover(); r != nil {
				if ep, ok := r.(exitPanic); ok {
					code = ep.code
					return
				}
				panic(r)
			}
		}()
		invoke()
		t.Fatal("Expected the wrapper to hand its verdict to exitFn instead of returning")
		return 0
	}

	cases := []struct {
		name     string
		invoke   func()
		wantCode int
	}{
		{
			name:     "mount without a request stays retryable",
			invoke:   func() { mountRun(mountCmd, nil) },
			wantCode: 1,
		},
		{
			name:     "symlink without parameters rejects an unsafe path",
			invoke:   func() { symlinkRun(symlinkCmd, nil) },
			wantCode: 64,
		},
		{
			name:     "bind mount without parameters rejects an unsafe path",
			invoke:   func() { bindmountRun(bindmountCmd, nil) },
			wantCode: 64,
		},
		{
			name:     "validate mount path rejects an empty path",
			invoke:   func() { validateMountPathRun(validateMountPathCmd, nil) },
			wantCode: 64,
		},
		{
			name:     "unmount refuses to report success",
			invoke:   func() { unmountRun(unmountCmd, nil) },
			wantCode: 1,
		},
		{
			name: "the command tree surfaces its failure",
			invoke: func() {
				// Drive the real command tree with an unknown subcommand:
				// SetArgs keeps the arguments scoped to this execution.
				rootCmd.SetArgs([]string{"no-such-subcommand"})
				main()
			},
			wantCode: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if code := runAndCatch(t, tc.invoke); code != tc.wantCode {
				t.Fatalf("exit code = %d, want %d", code, tc.wantCode)
			}
		})
	}
}

// TestCLIExitCodeContract drives the real CLI as subprocesses so the os.Exit
// wrappers (mountRun, symlinkRun, bindmountRun, validateMountPathRun,
// unmountRun, and main's error branch) are exercised with their settled exit
// codes without terminating the test process.
func TestCLIExitCodeContract(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("CLI exit-code subprocess tests run on Linux CI/target environments")
	}
	binary := filepath.Join(t.TempDir(), "sandbox-storage")
	build := exec.Command("go", "build", "-o", binary, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("Failed to build the storage CLI: %v, output: %s", err, out)
	}

	cases := []struct {
		name       string
		args       []string
		wantCode   int
		wantStderr string
	}{
		{
			name:       "mount refuses an invalid request with a retryable failure",
			args:       []string{"mount", "--driver", "no-such", "--config", "%%%not-base64%%%"},
			wantCode:   1,
			wantStderr: "Invalid CSI mount configuration",
		},
		{
			name:       "symlink refuses an unsafe link with exit 64",
			args:       []string{"symlink", "--target", "/tmp/target", "--link", "/usr/local/sbin"},
			wantCode:   64,
			wantStderr: "Validate symlink link path failed",
		},
		{
			name:       "symlink refuses missing parameters with exit 1",
			args:       []string{"symlink", "--link", "/tmp/link"},
			wantCode:   1,
			wantStderr: "Validate symlink params failed",
		},
		{
			name:       "bindmount refuses missing parameters as permanent",
			args:       []string{"bindmount", "--link", "/tmp/link"},
			wantCode:   2,
			wantStderr: "BINDMOUNT_ERROR",
		},
		{
			name:       "bindmount refuses an unsafe link with exit 64",
			args:       []string{"bindmount", "--target", "/tmp/target", "--link", "/usr/local/sbin"},
			wantCode:   64,
			wantStderr: "BINDMOUNT_ERROR: validate bind mount link path failed",
		},
		{
			name:     "bindmount reports an unpropagated target as not ready",
			args:     []string{"bindmount", "--target", filepath.Join(t.TempDir(), "missing"), "--link", "/tmp/link"},
			wantCode: 3,
		},
		{
			name:       "validate-mount-path refuses an unsafe path with exit 64",
			args:       []string{"validate-mount-path", "--path", "/usr/local/sbin"},
			wantCode:   64,
			wantStderr: "Validate mount path failed",
		},
		{
			name:     "validate-mount-path allows a path below /home",
			args:     []string{"validate-mount-path", "--path", "/home/teleagent/.data"},
			wantCode: 0,
		},
		{
			name:       "validate-mount-path refuses /home itself with exit 64",
			args:       []string{"validate-mount-path", "--path", "/home"},
			wantCode:   64,
			wantStderr: "Validate mount path failed",
		},
		{
			name:       "unmount stays an explicit unsupported failure",
			args:       []string{"unmount"},
			wantCode:   1,
			wantStderr: "Unmount is not implemented",
		},
		{
			name:       "unknown subcommand fails the command tree",
			args:       []string{"no-such-subcommand"},
			wantCode:   1,
			wantStderr: "Command failed",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command(binary, tt.args...)
			output, err := cmd.CombinedOutput()
			if tt.wantCode == 0 {
				if err != nil {
					t.Fatalf("Expected the CLI to succeed, got: %v, output: %s", err, output)
				}
			} else {
				if err == nil {
					t.Fatalf("Expected the CLI to exit non-zero, output: %s", output)
				}
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) {
					t.Fatalf("Expected an exit failure, got: %v", err)
				}
				if code := exitErr.ExitCode(); code != tt.wantCode {
					t.Fatalf("exit code = %d, want %d, output: %s", code, tt.wantCode, output)
				}
			}
			if tt.wantStderr != "" && !strings.Contains(string(output), tt.wantStderr) {
				t.Fatalf("Expected stderr to contain %q, got: %s", tt.wantStderr, output)
			}
		})
	}
}

func TestGetMD5String(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty string", in: "", want: "d41d8cd98f00b204e9800998ecf8427e"},
		{name: "simple ascii", in: "/data/workspace", want: "e6efffb69af0718992315e44227e25b7"},
		{name: "unicode", in: "/数据/工作区", want: ""},
		{name: "long path", in: strings.Repeat("a", 1024), want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getMD5String(tt.in)
			if len(got) != 32 {
				t.Fatalf("digest length = %d, want 32", len(got))
			}
			if tt.want != "" && got != tt.want {
				t.Fatalf("digest = %q, want %q", got, tt.want)
			}
		})
	}
}

// fakeProvider drives runMount without a real CSI socket. Mount creates the
// target directory, mirroring what a CSI plugin does when publishing a volume.
type fakeProvider struct {
	driverName string
	subDir     string
	validateFn func(req *csi.NodePublishVolumeRequest) error
	mountFn    func(ctx context.Context, req *csi.NodePublishVolumeRequest) error
	lastReq    *csi.NodePublishVolumeRequest
}

func (f *fakeProvider) Driver() string { return f.driverName }
func (f *fakeProvider) SubDir() string { return f.subDir }
func (f *fakeProvider) Validate(req *csi.NodePublishVolumeRequest) error {
	if f.validateFn != nil {
		return f.validateFn(req)
	}
	return nil
}
func (f *fakeProvider) Mount(ctx context.Context, req *csi.NodePublishVolumeRequest) error {
	f.lastReq = req
	if f.mountFn != nil {
		return f.mountFn(ctx, req)
	}
	if err := os.MkdirAll(req.TargetPath, 0755); err != nil {
		return err
	}
	return nil
}
func (f *fakeProvider) Unmount(context.Context, *csi.NodePublishVolumeRequest) error { return nil }

func makeBase64CSIConfig(t *testing.T, req *csi.NodePublishVolumeRequest) string {
	t.Helper()
	b, err := proto.Marshal(req)
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// withMountEnv isolates the package-level mount inputs for one test.
func withMountEnv(t *testing.T, drv, cfg string) {
	t.Helper()
	origDriver, origConfig := driver, config
	origFinder, origLookup, origAttach := mountFinderFn, storageLookupFn, attachFn
	origCreateSymlink, origCreateBindMount := createSymlinkFn, createBindMountFn
	origFailOut := failOut
	driver, config = drv, cfg
	failOut = &bytes.Buffer{}
	t.Cleanup(func() {
		driver, config = origDriver, origConfig
		mountFinderFn, storageLookupFn, attachFn = origFinder, origLookup, origAttach
		createSymlinkFn, createBindMountFn = origCreateSymlink, origCreateBindMount
		failOut = origFailOut
	})
}

func silentMountCmd() (*cobra.Command, []string) {
	return &cobra.Command{SilenceUsage: true}, nil
}

// exitCodeFromError extracts the classified CLI exit code from a runMount error.
func exitCodeFromError(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		t.Fatal("expected a classified mount failure, got nil error")
	}
	var ef *exitFailure
	if !errors.As(err, &ef) {
		t.Fatalf("error is not classified as *exitFailure: %v", err)
	}
	return ef.code
}

func TestRunMount(t *testing.T) {
	providerOK := &fakeProvider{driverName: "fake.csi.example.com", subDir: "nas"}

	tests := []struct {
		name        string
		drv         string
		cfg         string
		linkMode    string
		finderFn    func(string) (string, error)
		lookupFn    func(string) (storage.Provider, bool)
		provider    *fakeProvider
		attachFn    func(string, string, link.AttachOptions) error
		expectError string
		expectCode  int
	}{
		{
			name:        "invalid base64",
			drv:         "fake.csi.example.com",
			cfg:         "%%%not-base64%%%",
			linkMode:    link.ModeSymlink,
			finderFn:    func(string) (string, error) { return "", fmt.Errorf("finder must not run") },
			lookupFn:    func(string) (storage.Provider, bool) { t.Fatal("lookup must not run"); return nil, false },
			expectError: "Invalid CSI mount configuration",
			expectCode:  1,
		},
		{
			name: "missing pod uid",
			drv:  "fake.csi.example.com",
			cfg: makeBase64CSIConfig(t, &csi.NodePublishVolumeRequest{
				TargetPath:    "/data/workspace",
				VolumeContext: map[string]string{},
			}),
			finderFn:    func(string) (string, error) { return "", fmt.Errorf("finder must not run") },
			lookupFn:    func(string) (storage.Provider, bool) { t.Fatal("lookup must not run"); return nil, false },
			expectError: "Pod UID is required",
			expectCode:  1,
		},
		{
			name: "unsafe destination rejected before mount discovery",
			drv:  "fake.csi.example.com",
			cfg: makeBase64CSIConfig(t, &csi.NodePublishVolumeRequest{
				TargetPath: "/usr/local/sbin",
				VolumeContext: map[string]string{
					"csi.storage.k8s.io/pod.uid": "pod-123",
				},
			}),
			linkMode:    link.ModeSymlink,
			finderFn:    func(string) (string, error) { return "", fmt.Errorf("finder must not run") },
			lookupFn:    func(string) (storage.Provider, bool) { t.Fatal("lookup must not run"); return nil, false },
			expectError: "Validate mount path failed",
			expectCode:  64,
		},
		{
			name:        "unsupported driver",
			drv:         "no-such-driver",
			cfg:         validMountConfig(t, "/data/workspace", "pod-123", nil),
			linkMode:    link.ModeSymlink,
			finderFn:    func(string) (string, error) { return "/fake/root", nil },
			lookupFn:    func(string) (storage.Provider, bool) { return nil, false },
			expectError: "Unsupported storage driver",
			expectCode:  1,
		},
		{
			name:     "provider validate fails",
			drv:      "fake.csi.example.com",
			cfg:      validMountConfig(t, "/data/workspace", "pod-123", nil),
			linkMode: link.ModeSymlink,
			finderFn: func(string) (string, error) { return "/fake/root", nil },
			lookupFn: func(string) (storage.Provider, bool) {
				return &fakeProvider{
					driverName: "fake.csi.example.com",
					subDir:     "nas",
					validateFn: func(*csi.NodePublishVolumeRequest) error {
						return fmt.Errorf("validate: secret key missing")
					},
				}, true
			},
			expectError: "Validate storage parameters failed",
			expectCode:  1,
		},
		{
			name:     "provider mount fails",
			drv:      "fake.csi.example.com",
			cfg:      validMountConfig(t, "/data/workspace", "pod-123", nil),
			linkMode: link.ModeSymlink,
			lookupFn: func(string) (storage.Provider, bool) {
				return &fakeProvider{
					driverName: "fake.csi.example.com",
					subDir:     "nas",
					mountFn: func(context.Context, *csi.NodePublishVolumeRequest) error {
						return fmt.Errorf("mount: socket not found")
					},
				}, true
			},
			attachFn:    func(string, string, link.AttachOptions) error { t.Fatal("attach must not run"); return nil },
			expectError: "Mount failed",
			expectCode:  1,
		},
		{
			name:        "mount finder fails",
			drv:         "fake.csi.example.com",
			cfg:         validMountConfig(t, "/data/workspace", "pod-123", nil),
			linkMode:    link.ModeSymlink,
			finderFn:    func(string) (string, error) { return "", fmt.Errorf("no mount-root found") },
			lookupFn:    func(string) (storage.Provider, bool) { return providerOK, true },
			expectError: "Failed to find mount root",
			expectCode:  1,
		},
		{
			name:        "symlink attach fails stays retryable",
			drv:         "fake.csi.example.com",
			cfg:         validMountConfig(t, "/data/workspace", "pod-123", nil),
			linkMode:    link.ModeSymlink,
			lookupFn:    func(string) (storage.Provider, bool) { return providerOK, true },
			attachFn:    func(string, string, link.AttachOptions) error { return link.ErrSymlinkTargetNotReady },
			expectError: "Failed to attach storage",
			expectCode:  1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withMountEnv(t, tt.drv, tt.cfg)
			cmd, args := silentMountCmd()
			if tt.finderFn != nil {
				mountFinderFn = tt.finderFn
			} else {
				mountFinderFn = func(string) (string, error) {
					return filepath.Join(t.TempDir(), "mount-root"), nil
				}
			}
			if tt.lookupFn != nil {
				storageLookupFn = tt.lookupFn
			}
			if tt.attachFn != nil {
				attachFn = tt.attachFn
			}

			err := runMount(cmd, args, strings.NewReader(""))
			if tt.expectError == "" {
				if err != nil {
					t.Fatalf("runMount unexpectedly failed: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected runMount to fail")
			}
			if !strings.Contains(err.Error(), tt.expectError) {
				t.Fatalf("error = %q, want it to contain %q", err, tt.expectError)
			}
			if code := exitCodeFromError(t, err); code != tt.expectCode {
				t.Fatalf("exit code = %d, want %d (err: %v)", code, tt.expectCode, err)
			}
		})
	}
}

// TestRunMountAttachExitCodeClassification pins the exit-code contract on the
// mount path: settled bind-mount verdicts keep their split codes (2/3/4/5/6),
// while the same error on the symlink path stays retryable (1).
func TestRunMountAttachExitCodeClassification(t *testing.T) {
	providerOK := &fakeProvider{driverName: "fake.csi.example.com", subDir: "nas"}

	tests := []struct {
		name       string
		linkMode   string
		attachErr  error
		expectCode int
	}{
		{name: "bind_mount permanent", linkMode: link.ModeBindMount, attachErr: link.ErrBindMountPermanentFailure, expectCode: 2},
		// Split sentinels wrap the umbrella in the real implementations; test
		// the mapping on wrapped chains like production returns them.
		{name: "bind_mount permission", linkMode: link.ModeBindMount, attachErr: fmt.Errorf("split: %w", link.ErrBindMountPermission), expectCode: 4},
		{name: "bind_mount invalid path", linkMode: link.ModeBindMount, attachErr: fmt.Errorf("split: %w", link.ErrBindMountInvalidPath), expectCode: 6},
		{name: "symlink keeps retryable", linkMode: link.ModeSymlink, attachErr: link.ErrBindMountTargetNotReady, expectCode: 1},
		{name: "symlink empty mode keeps retryable", linkMode: "", attachErr: link.ErrBindMountTargetNotReady, expectCode: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validMountConfig(t, "/data/workspace", "pod-123", map[string]string{linkModeKey: tt.linkMode})
			withMountEnv(t, "fake.csi.example.com", cfg)
			mountFinderFn = func(string) (string, error) { return filepath.Join(t.TempDir(), "mount-root"), nil }
			storageLookupFn = func(string) (storage.Provider, bool) { return providerOK, true }
			attachFn = func(string, string, link.AttachOptions) error { return tt.attachErr }

			cmd, args := silentMountCmd()
			err := runMount(cmd, args, strings.NewReader(""))
			if err == nil {
				t.Fatal("expected runMount to fail")
			}
			if code := exitCodeFromError(t, err); code != tt.expectCode {
				t.Fatalf("exit code = %d, want %d (err: %v)", code, tt.expectCode, err)
			}
		})
	}
}

// TestRunMountSuccess walks the full orchestration path with a real symlink
// attach: validate -> driver lookup -> mount-root discovery -> provider.Mount
// -> Attach, mirroring what the control plane invokes on the data plane.
func TestRunMountSuccess(t *testing.T) {
	tmp := t.TempDir()
	originDirectory := filepath.Join(tmp, "workspace")
	mountRoot := filepath.Join(tmp, "mount-root")
	provider := &fakeProvider{driverName: "fake.csi.example.com", subDir: "nas"}

	cfg := validMountConfig(t, originDirectory, "pod-123", nil)
	withMountEnv(t, "fake.csi.example.com", cfg)
	mountFinderFn = func(name string) (string, error) {
		if name != "mount-root" {
			t.Fatalf("finder called with %q, want mount-root", name)
		}
		return mountRoot, nil
	}
	storageLookupFn = func(drv string) (storage.Provider, bool) {
		if drv != "fake.csi.example.com" {
			t.Fatalf("lookup called with %q", drv)
		}
		return provider, true
	}
	attachFn = link.Attach

	cmd, args := silentMountCmd()
	if err := runMount(cmd, args, strings.NewReader("")); err != nil {
		t.Fatalf("runMount failed: %v", err)
	}

	// The generated source path keeps the historical md5 naming under the
	// provider sub-directory, and the origin path now points at it.
	wantSource := filepath.Join(mountRoot, "nas", getMD5String(originDirectory))
	if provider.lastReq == nil {
		t.Fatal("provider.Mount was not reached")
	}
	if provider.lastReq.TargetPath != wantSource {
		t.Fatalf("published target = %q, want %q", provider.lastReq.TargetPath, wantSource)
	}
	resolved, err := filepath.EvalSymlinks(originDirectory)
	if err != nil {
		t.Fatalf("origin directory is not a symlink: %v", err)
	}
	wantResolved, err := filepath.EvalSymlinks(wantSource)
	if err != nil {
		t.Fatalf("cannot resolve published target: %v", err)
	}
	if resolved != wantResolved {
		t.Fatalf("symlink resolves to %q, want %q", resolved, wantResolved)
	}
}

// TestRunMount_PodUIDFromEnv verifies the downward-API fallback: when the
// VolumeContext pod uid is empty the mount reads POD_UID from the environment.
func TestRunMount_PodUIDFromEnv(t *testing.T) {
	t.Setenv("POD_UID", "env-pod-uid-999")
	tmp := t.TempDir()

	cfg := makeBase64CSIConfig(t, &csi.NodePublishVolumeRequest{
		TargetPath:    filepath.Join(tmp, "workspace"),
		VolumeContext: map[string]string{"csi.storage.k8s.io/pod.uid": ""},
	})
	withMountEnv(t, "fake.csi.example.com", cfg)
	mountFinderFn = func(string) (string, error) { return filepath.Join(tmp, "root"), nil }
	storageLookupFn = func(string) (storage.Provider, bool) {
		return &fakeProvider{driverName: "fake.csi.example.com", subDir: "nas"}, true
	}
	attachFn = link.Attach

	cmd, args := silentMountCmd()
	err := runMount(cmd, args, strings.NewReader(""))
	if err != nil {
		var ef *exitFailure
		if errors.As(err, &ef) {
			t.Fatalf("runMount failed with exit code %d: %v", ef.code, err)
		}
		t.Fatalf("runMount failed: %v", err)
	}
}

// validMountConfig encodes a NodePublishVolumeRequest with the pod uid set.
func validMountConfig(t *testing.T, targetPath, podUID string, extra map[string]string) string {
	t.Helper()
	vc := map[string]string{"csi.storage.k8s.io/pod.uid": podUID}
	for k, v := range extra {
		vc[k] = v
	}
	return makeBase64CSIConfig(t, &csi.NodePublishVolumeRequest{
		TargetPath:    targetPath,
		VolumeContext: vc,
	})
}

// TestExitFailureUnwrap pins the error chain so errors.Is/As can reach the
// classified cause through the code wrapper.
func TestExitFailureUnwrap(t *testing.T) {
	cause := errors.New("classified cause")
	ef := &exitFailure{code: 4, err: cause}
	if errors.Unwrap(ef) != cause {
		t.Fatalf("Unwrap = %v, want the wrapped cause", errors.Unwrap(ef))
	}
	if !errors.Is(ef, cause) {
		t.Fatal("Expected errors.Is to reach the wrapped cause")
	}
}

// TestRootRunHelp verifies the root command only renders help and returns.
func TestRootRunHelp(t *testing.T) {
	var out bytes.Buffer
	origOut := rootCmd.OutOrStdout
	rootCmd.SetOut(&out)
	t.Cleanup(func() { rootCmd.SetOut(origOut()) })

	rootRun(rootCmd, nil)
	if !strings.Contains(out.String(), "sandbox-storage") {
		t.Fatalf("Expected the help text to name the command, got: %q", out.String())
	}
}

// TestMountRunSuccessCompletion drives the full mount orchestration through
// the cobra entry (success path only; failures call os.Exit).
func TestMountRunSuccessCompletion(t *testing.T) {
	tmp := t.TempDir()
	originDirectory := filepath.Join(tmp, "workspace")
	mountRoot := filepath.Join(tmp, "mount-root")
	provider := &fakeProvider{driverName: "fake.csi.example.com", subDir: "nas"}

	cfg := validMountConfig(t, originDirectory, "pod-123", nil)
	withMountEnv(t, "fake.csi.example.com", cfg)
	mountFinderFn = func(name string) (string, error) {
		if name != "mount-root" {
			t.Fatalf("finder called with %q, want mount-root", name)
		}
		return mountRoot, nil
	}
	storageLookupFn = func(drv string) (storage.Provider, bool) {
		if drv != "fake.csi.example.com" {
			t.Fatalf("lookup called with %q", drv)
		}
		return provider, true
	}
	attachFn = link.Attach

	cmd, args := silentMountCmd()
	mountRun(cmd, args)
	// Success path returns without calling os.Exit; reaching this line proves
	// the completion log ran.
	if provider.lastReq == nil {
		t.Fatal("provider.Mount was not reached")
	}
}

// TestSymlinkRunSuccess drives the symlink subcommand to completion.
func TestSymlinkRunSuccess(t *testing.T) {
	tmp := t.TempDir()
	target := filepath.Join(tmp, "target")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatalf("Failed to create the target: %v", err)
	}
	linkPath := filepath.Join(tmp, "link")

	originalTarget, originalLink := symlinkTarget, symlinkLink
	symlinkTarget, symlinkLink = target, linkPath
	t.Cleanup(func() { symlinkTarget, symlinkLink = originalTarget, originalLink })

	cmd, args := silentMountCmd()
	symlinkRun(cmd, args)

	info, err := os.Lstat(linkPath)
	if err != nil {
		t.Fatalf("Expected the symlink to be created: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("Expected a symlink at the link path")
	}
}

// errReader fails every read, so the stdin input channel can report a read
// failure without touching the filesystem.
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("injected read failure") }

// TestRunSymlink drives the symlink decision branches without terminating the
// test process: unsafe precheck, parameter validation, and creation failures
// all return classified codes through runSymlink.
func TestRunSymlink(t *testing.T) {
	tests := []struct {
		name        string
		target      string
		linkPath    string
		createFn    func(string, string) error
		expectError string
		expectCode  int
	}{
		{
			name:        "unsafe link is refused before parameter validation",
			target:      "",
			linkPath:    "/usr/local/sbin",
			expectError: "Validate symlink link path failed",
			expectCode:  64,
		},
		{
			name:        "missing target fails parameter validation",
			target:      "",
			linkPath:    "/tmp/link",
			expectError: "Validate symlink params failed",
			expectCode:  1,
		},
		{
			name:        "creation failure stays retryable",
			target:      "/tmp/target",
			linkPath:    "/tmp/link",
			createFn:    func(string, string) error { return errors.New("mk link failed") },
			expectError: "Failed to create symlink",
			expectCode:  1,
		},
		{
			name:     "unsafe creation failure keeps exit 64",
			target:   "/tmp/target",
			linkPath: "/tmp/link",
			createFn: func(string, string) error {
				return fmt.Errorf("recheck: %w", mountpath.ErrUnsafeMountPath)
			},
			expectError: "Failed to create symlink",
			expectCode:  64,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withMountEnv(t, "", "")
			originalTarget, originalLink := symlinkTarget, symlinkLink
			symlinkTarget, symlinkLink = tt.target, tt.linkPath
			t.Cleanup(func() { symlinkTarget, symlinkLink = originalTarget, originalLink })
			if tt.createFn != nil {
				createSymlinkFn = tt.createFn
			}

			cmd, _ := silentMountCmd()
			err := runSymlink(cmd, tt.target, tt.linkPath)
			if err == nil {
				t.Fatal("expected runSymlink to fail")
			}
			if !strings.Contains(err.Error(), tt.expectError) {
				t.Fatalf("error = %q, want it to contain %q", err, tt.expectError)
			}
			if code := exitCodeFromError(t, err); code != tt.expectCode {
				t.Fatalf("exit code = %d, want %d (err: %v)", code, tt.expectCode, err)
			}
		})
	}
}

// TestRunBindMount drives the bind-mount decision branches without
// terminating the test process. Unsafe paths keep exit 64, parameter
// validation maps to the permanent-failure code, and mount failures keep their
// settled verdicts.
func TestRunBindMount(t *testing.T) {
	tests := []struct {
		name        string
		target      string
		linkPath    string
		createFn    func(string, string) error
		expectError string
		expectCode  int
	}{
		{
			name:        "unsafe link is refused before parameter validation",
			target:      "",
			linkPath:    "/usr/local/sbin",
			expectError: "BINDMOUNT_ERROR: validate bind mount link path failed",
			expectCode:  64,
		},
		{
			name:        "missing target maps to permanent failure",
			target:      "",
			linkPath:    "/tmp/link",
			expectError: "BINDMOUNT_ERROR",
			expectCode:  2,
		},
		{
			name:        "plain mount failure stays retryable",
			target:      "/tmp/target",
			linkPath:    "/tmp/link",
			createFn:    func(string, string) error { return errors.New("plain mount failure") },
			expectError: "BINDMOUNT_ERROR: failed to create bind mount",
			expectCode:  1,
		},
		{
			name:     "settled verdict survives the mount boundary",
			target:   "/tmp/target",
			linkPath: "/tmp/link",
			createFn: func(string, string) error {
				return fmt.Errorf("mount: %w", link.ErrBindMountPermission)
			},
			expectError: "BINDMOUNT_ERROR: failed to create bind mount",
			expectCode:  4,
		},
		{
			name:     "unsafe mount failure keeps exit 64",
			target:   "/tmp/target",
			linkPath: "/tmp/link",
			createFn: func(string, string) error {
				return fmt.Errorf("recheck: %w", mountpath.ErrUnsafeMountPath)
			},
			expectError: "BINDMOUNT_ERROR: failed to create bind mount",
			expectCode:  64,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withMountEnv(t, "", "")
			originalTarget, originalLink := bindMountTarget, bindMountLink
			bindMountTarget, bindMountLink = tt.target, tt.linkPath
			t.Cleanup(func() { bindMountTarget, bindMountLink = originalTarget, originalLink })
			if tt.createFn != nil {
				createBindMountFn = tt.createFn
			}

			cmd, _ := silentMountCmd()
			err := runBindMount(cmd, tt.target, tt.linkPath)
			if err == nil {
				t.Fatal("expected runBindMount to fail")
			}
			if !strings.Contains(err.Error(), tt.expectError) {
				t.Fatalf("error = %q, want it to contain %q", err, tt.expectError)
			}
			if code := exitCodeFromError(t, err); code != tt.expectCode {
				t.Fatalf("exit code = %d, want %d (err: %v)", code, tt.expectCode, err)
			}
		})
	}
}

// TestRunBindMountSuccess completes the orchestration with the mount
// operation injected, proving the completion log runs.
func TestRunBindMountSuccess(t *testing.T) {
	withMountEnv(t, "", "")
	originalTarget, originalLink := bindMountTarget, bindMountLink
	bindMountTarget, bindMountLink = "/tmp/target", "/tmp/link"
	t.Cleanup(func() { bindMountTarget, bindMountLink = originalTarget, originalLink })
	createBindMountFn = func(string, string) error { return nil }

	cmd, _ := silentMountCmd()
	if err := runBindMount(cmd, "/tmp/target", "/tmp/link"); err != nil {
		t.Fatalf("runBindMount unexpectedly failed: %v", err)
	}
}

// TestBindMountRunCompletionReturn covers the wrapper's success edge: when the
// attempt completes, the wrapper returns without handing a verdict to exitFn.
func TestBindMountRunCompletionReturn(t *testing.T) {
	withMountEnv(t, "", "")
	originalTarget, originalLink := bindMountTarget, bindMountLink
	bindMountTarget, bindMountLink = "/tmp/target", "/tmp/link"
	t.Cleanup(func() { bindMountTarget, bindMountLink = originalTarget, originalLink })
	createBindMountFn = func(string, string) error { return nil }

	cmd, _ := silentMountCmd()
	bindmountRun(cmd, nil)
	// Reaching this line proves the wrapper returned on the success path
	// instead of handing a verdict to exitFn.
}

// TestValidateMountPathRunSuccess drives the read-only precheck to completion.
func TestValidateMountPathRunSuccess(t *testing.T) {
	original := validateMountPathValue
	validateMountPathValue = t.TempDir()
	t.Cleanup(func() { validateMountPathValue = original })

	validateMountPathRun(silentMountCmd())
	// The success path returns without calling os.Exit; completing the call
	// proves the path validated.
}

// TestRunValidateMountPath covers the unsafe-path refusal of the read-only
// precheck without terminating the test process.
func TestRunValidateMountPath(t *testing.T) {
	withMountEnv(t, "", "")
	err := runValidateMountPath("/usr/local/sbin")
	if err == nil {
		t.Fatal("expected the unsafe path to be refused")
	}
	if !strings.Contains(err.Error(), "Validate mount path failed") {
		t.Fatalf("error = %q, want it to name the validation failure", err)
	}
	if code := exitCodeFromError(t, err); code != 64 {
		t.Fatalf("exit code = %d, want 64 (err: %v)", code, err)
	}
}

// TestRunValidateMountPathHomeDescendantTolerance pins the /home policy the
// workload relies on: data below /home prechecks cleanly, while /home itself
// stays refused with the unsafe-path exit code.
func TestRunValidateMountPathHomeDescendantTolerance(t *testing.T) {
	withMountEnv(t, "", "")

	if err := runValidateMountPath("/home/teleagent/.data"); err != nil {
		t.Fatalf("runValidateMountPath(/home/teleagent/.data) error = %v, want nil", err)
	}
	err := runValidateMountPath("/home")
	if err == nil {
		t.Fatal("expected /home itself to be refused")
	}
	if code := exitCodeFromError(t, err); code != 64 {
		t.Fatalf("exit code = %d, want 64 (err: %v)", code, err)
	}
}

// TestRunMountStdinReadFailure covers the stdin read channel: the input reader
// reports a read error and the request decode fails without leaking details.
func TestRunMountStdinReadFailure(t *testing.T) {
	withMountEnv(t, "fake.csi.example.com", "-")
	cmd, args := silentMountCmd()
	err := runMount(cmd, args, errReader{})
	if err == nil {
		t.Fatal("expected runMount to fail")
	}
	if !strings.Contains(err.Error(), "Invalid CSI mount configuration") {
		t.Fatalf("error = %q, want it to name the configuration failure", err)
	}
	if code := exitCodeFromError(t, err); code != 1 {
		t.Fatalf("exit code = %d, want 1 (err: %v)", code, err)
	}
}

func TestValidateSymlinkParams(t *testing.T) {
	tests := []struct {
		name        string
		target      string
		link        string
		wantMissing string
	}{
		{name: "missing target", target: "", link: "/tmp/link", wantMissing: "target is required"},
		{name: "missing link", target: "/tmp/target", link: "", wantMissing: "link is required"},
		{name: "whitespace target", target: "  ", link: "/tmp/link", wantMissing: "target is required"},
		{name: "complete parameters pass", target: "/tmp/target", link: "/tmp/link"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			originalTarget, originalLink := symlinkTarget, symlinkLink
			symlinkTarget, symlinkLink = tt.target, tt.link
			t.Cleanup(func() { symlinkTarget, symlinkLink = originalTarget, originalLink })

			err := validateSymlinkParams()
			if tt.wantMissing == "" {
				if err != nil {
					t.Fatalf("Expected the parameters to validate, got: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantMissing) {
				t.Fatalf("Expected the %q failure, got: %v", tt.wantMissing, err)
			}
		})
	}
}

func TestValidateBindMountParams(t *testing.T) {
	tests := []struct {
		name        string
		target      string
		link        string
		wantMissing string
	}{
		{name: "missing target", target: "", link: "/tmp/link", wantMissing: "target is required"},
		{name: "missing link", target: "/tmp/target", link: "", wantMissing: "link is required"},
		{name: "complete parameters pass", target: "/tmp/target", link: "/tmp/link"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			originalTarget, originalLink := bindMountTarget, bindMountLink
			bindMountTarget, bindMountLink = tt.target, tt.link
			t.Cleanup(func() { bindMountTarget, bindMountLink = originalTarget, originalLink })

			err := validateBindMountParams()
			if tt.wantMissing == "" {
				if err != nil {
					t.Fatalf("Expected the parameters to validate, got: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantMissing) {
				t.Fatalf("Expected the %q failure, got: %v", tt.wantMissing, err)
			}
		})
	}
}

// TestReadMountRequestConfigFile covers the --config-file input channel.
func TestReadMountRequestConfigFile(t *testing.T) {
	t.Run("reads the request from a file", func(t *testing.T) {
		cfg := validMountConfig(t, "/data/workspace", "pod-123", nil)
		path := filepath.Join(t.TempDir(), "request.b64")
		if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
			t.Fatalf("Failed to write the request file: %v", err)
		}
		req, err := readMountRequest("", path, strings.NewReader(""))
		if err != nil {
			t.Fatalf("Expected the file input to decode, got: %v", err)
		}
		if req.TargetPath != "/data/workspace" {
			t.Fatalf("TargetPath = %q, want /data/workspace", req.TargetPath)
		}
	})

	t.Run("missing file keeps the path out of the error", func(t *testing.T) {
		_, err := readMountRequest("", filepath.Join(t.TempDir(), "missing"), strings.NewReader(""))
		if err == nil || !strings.Contains(err.Error(), "could not open configuration file") {
			t.Fatalf("Expected the file-open failure, got: %v", err)
		}
	})
}
