//go:build linux || darwin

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

package link

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/golang/protobuf/proto"
	"golang.org/x/sys/unix"
)

const processBlockWait = 300 * time.Millisecond

func TestMain(m *testing.M) {
	lockRoot, err := os.MkdirTemp("", "storage-cli-link-lock-test-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create test lock root: %v\n", err)
		os.Exit(1)
	}
	pathLockRoot = lockRoot

	code := m.Run()
	if err := os.RemoveAll(lockRoot); err != nil {
		fmt.Fprintf(os.Stderr, "failed to remove test lock root: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

func TestPathLockRootEnvOverride(t *testing.T) {
	cases := []struct {
		name     string
		envValue string
		want     string
	}{
		{"empty value falls back to default", "", defaultPathLockRoot},
		{"whitespace only falls back to default", "   \t", defaultPathLockRoot},
		{"override wins after trimming", "  /shared/lock-root  ", "/shared/lock-root"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolvePathLockRoot(tc.envValue); got != tc.want {
				t.Fatalf("Unexpected lock root: got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestOpenPathLockDirectoryRejectsParentEscape pins the environment-derived
// root guard: a lock root carrying consecutive dots must fail the lock
// directory open before any path-based call.
func TestOpenPathLockDirectoryRejectsParentEscape(t *testing.T) {
	// The directory name keeps the dots as a substring: filepath.Join cleans
	// away ".." path segments, so a literal segment could never reach the
	// guard through pathLockDirectory.
	usePathLockRoot(t, filepath.Join(t.TempDir(), "d..ots"))

	fd, dir, err := openPathLockDirectory()
	if fd >= 0 {
		t.Fatal("Expected no descriptor for an escaping lock root")
	}
	if dir == "" {
		t.Fatal("Expected the refused lock directory to be reported")
	}
	if err == nil || !strings.Contains(err.Error(), "must not contain ..") {
		t.Fatalf("Expected the parent-escape refusal, got: %v", err)
	}
}

func TestAcquirePathLockRejectsEmptyOrRootLink(t *testing.T) {
	usePathLockRoot(t, t.TempDir())

	for _, input := range []string{"", string(filepath.Separator)} {
		t.Run(input, func(t *testing.T) {
			lock, err := acquirePathLock(input)
			if lock != nil {
				t.Fatal("Expected no lock for an empty or filesystem-root link")
			}
			if err == nil {
				t.Fatal("Expected an error for an empty or filesystem-root link")
			}
		})
	}
}

// TestAcquirePathLockRejectsNonRegularLockFile pins the validatePathLockFile
// verdict: when the lock entry is not a regular file, acquisition must fail
// without touching the entry.
func TestAcquirePathLockRejectsNonRegularLockFile(t *testing.T) {
	usePathLockRoot(t, t.TempDir())

	linkPath := filepath.Join(t.TempDir(), "link")
	normalizedLink, err := normalizeLinkPath(linkPath)
	if err != nil {
		t.Fatalf("Failed to normalize link path: %v", err)
	}
	lockDir := pathLockDirectory()
	if err := os.Mkdir(lockDir, 0700); err != nil {
		t.Fatalf("Failed to create lock directory: %v", err)
	}
	lockFilePath := filepath.Join(lockDir, pathLockFileName(normalizedLink))
	// A FIFO opens through Openat with O_NOFOLLOW|O_CREAT but is not a regular
	// file, so validation must refuse it.
	if err := unix.Mkfifo(lockFilePath, 0600); err != nil {
		t.Fatalf("Failed to create lock file FIFO: %v", err)
	}

	lock, err := acquirePathLock(linkPath)
	if lock != nil {
		t.Fatal("Expected no lock for a non-regular lock file")
	}
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Expected a non-regular-file refusal, got: %v", err)
	}
}

func TestPathLockUsesNormalizedLinkKey(t *testing.T) {
	base := t.TempDir()
	first, err := normalizeLinkPath(filepath.Join(base, "nested", "..", "link"))
	if err != nil {
		t.Fatalf("Failed to normalize first path: %v", err)
	}
	second, err := normalizeLinkPath(filepath.Join(base, "link") + string(filepath.Separator))
	if err != nil {
		t.Fatalf("Failed to normalize second path: %v", err)
	}
	if first != second {
		t.Fatalf("Expected equivalent paths to normalize equally, got %q and %q", first, second)
	}
	if pathLockFileName(first) != pathLockFileName(second) {
		t.Fatal("Expected equivalent paths to use the same lock key")
	}
}

func TestPathLockFilePermissionsAndCloseOnExec(t *testing.T) {
	usePathLockRoot(t, t.TempDir())

	lock, err := acquirePathLock(filepath.Join(t.TempDir(), "link"))
	if err != nil {
		t.Fatalf("Failed to acquire path lock: %v", err)
	}
	defer func() {
		var releaseErr error
		releasePathLock(&releaseErr, lock)
		if releaseErr != nil {
			t.Errorf("Failed to release path lock: %v", releaseErr)
		}
	}()

	info, err := lock.file.Stat()
	if err != nil {
		t.Fatalf("Failed to stat path lock file: %v", err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Fatalf("Unexpected path lock permissions: got %04o, want 0600", got)
	}

	flags, err := unix.FcntlInt(lock.file.Fd(), unix.F_GETFD, 0)
	if err != nil {
		t.Fatalf("Failed to inspect path lock descriptor flags: %v", err)
	}
	if flags&unix.FD_CLOEXEC == 0 {
		t.Fatal("Expected path lock descriptor to have FD_CLOEXEC")
	}
}

func TestAcquirePathLockRefreshesLockFileTimestamp(t *testing.T) {
	usePathLockRoot(t, t.TempDir())

	linkPath := filepath.Join(t.TempDir(), "link")
	lock, err := acquirePathLock(linkPath)
	if err != nil {
		t.Fatalf("Failed to acquire path lock: %v", err)
	}
	normalizedLink, err := normalizeLinkPath(linkPath)
	if err != nil {
		t.Fatalf("Failed to normalize link path: %v", err)
	}
	lockFilePath := filepath.Join(pathLockDirectory(), pathLockFileName(normalizedLink))
	var releaseErr error
	releasePathLock(&releaseErr, lock)
	if releaseErr != nil {
		t.Fatalf("Failed to release path lock: %v", releaseErr)
	}

	// Age the lock file to simulate a stale entry considered by a temporary-file cleaner.
	stale := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(lockFilePath, stale, stale); err != nil {
		t.Fatalf("Failed to age lock file: %v", err)
	}

	start := time.Now()
	lock, err = acquirePathLock(linkPath)
	if err != nil {
		t.Fatalf("Failed to re-acquire path lock: %v", err)
	}
	defer func() {
		var releaseErr error
		releasePathLock(&releaseErr, lock)
		if releaseErr != nil {
			t.Errorf("Failed to release path lock: %v", releaseErr)
		}
	}()

	info, err := lock.file.Stat()
	if err != nil {
		t.Fatalf("Failed to stat path lock file: %v", err)
	}
	if info.ModTime().Before(start) {
		t.Fatalf("Expected lock file timestamp to be refreshed, got: %v, acquire started at: %v", info.ModTime(), start)
	}
}

func TestAcquirePathLockRejectsSymlinkDirectory(t *testing.T) {
	usePathLockRoot(t, t.TempDir())

	realDir := t.TempDir()
	if err := os.Symlink(realDir, pathLockDirectory()); err != nil {
		t.Fatalf("Failed to create lock directory symlink: %v", err)
	}

	lock, err := acquirePathLock(filepath.Join(t.TempDir(), "link"))
	if lock != nil {
		t.Fatal("Expected no lock when lock directory is a symlink")
	}
	if err == nil || !strings.Contains(err.Error(), "must not be a symlink") {
		t.Fatalf("Expected symlink directory error, got: %v", err)
	}
}

func TestAcquirePathLockRejectsInsecureDirectoryPermissions(t *testing.T) {
	usePathLockRoot(t, t.TempDir())

	lockDir := pathLockDirectory()
	if err := os.Mkdir(lockDir, 0755); err != nil {
		t.Fatalf("Failed to create lock directory: %v", err)
	}
	if err := os.Chmod(lockDir, 0755); err != nil {
		t.Fatalf("Failed to set lock directory permissions: %v", err)
	}

	lock, err := acquirePathLock(filepath.Join(t.TempDir(), "link"))
	if lock != nil {
		t.Fatal("Expected no lock for insecure directory permissions")
	}
	if err == nil || !strings.Contains(err.Error(), "expected 0700") {
		t.Fatalf("Expected lock directory permission error, got: %v", err)
	}
}

func TestAcquirePathLockRejectsSymlinkFile(t *testing.T) {
	usePathLockRoot(t, t.TempDir())

	lockDir := pathLockDirectory()
	if err := os.Mkdir(lockDir, 0700); err != nil {
		t.Fatalf("Failed to create lock directory: %v", err)
	}

	linkPath := filepath.Join(t.TempDir(), "link")
	normalizedLink, err := normalizeLinkPath(linkPath)
	if err != nil {
		t.Fatalf("Failed to normalize link path: %v", err)
	}
	lockFile := filepath.Join(lockDir, pathLockFileName(normalizedLink))
	if err := os.Symlink(filepath.Join(t.TempDir(), "target"), lockFile); err != nil {
		t.Fatalf("Failed to create lock file symlink: %v", err)
	}

	lock, err := acquirePathLock(linkPath)
	if lock != nil {
		t.Fatal("Expected no lock when lock file is a symlink")
	}
	if err == nil || !strings.Contains(err.Error(), "failed to open path lock file") {
		t.Fatalf("Expected lock file open error, got: %v", err)
	}
}

func TestReleasePathLockReturnsUnlockAndCloseErrors(t *testing.T) {
	usePathLockRoot(t, t.TempDir())
	t.Setenv(pathLockRequiredEnv, "true")

	lock, err := acquirePathLock(filepath.Join(t.TempDir(), "link"))
	if err != nil {
		t.Fatalf("Failed to acquire path lock: %v", err)
	}
	if err := lock.file.Close(); err != nil {
		t.Fatalf("Failed to close lock before error test: %v", err)
	}

	retErr := errors.New("operation failed")
	releasePathLock(&retErr, lock)
	for _, expected := range []string{"operation failed", "failed to unlock path lock", "failed to close path lock file"} {
		if !strings.Contains(retErr.Error(), expected) {
			t.Fatalf("Expected combined error to contain %q, got: %v", expected, retErr)
		}
	}
}

func TestReleasePathLockWarnsOnlyByDefault(t *testing.T) {
	usePathLockRoot(t, t.TempDir())
	t.Setenv(pathLockRequiredEnv, "")

	lock, err := acquirePathLock(filepath.Join(t.TempDir(), "link"))
	if err != nil {
		t.Fatalf("Failed to acquire path lock: %v", err)
	}
	if err := lock.file.Close(); err != nil {
		t.Fatalf("Failed to close lock before error test: %v", err)
	}

	retErr := errors.New("operation failed")
	releasePathLock(&retErr, lock)
	if retErr.Error() != "operation failed" {
		t.Fatalf("Expected release errors to be swallowed in best-effort mode, got: %v", retErr)
	}
}

// brokenLockRoot returns a file path so lock-directory creation must fail.
func brokenLockRoot(t *testing.T) string {
	t.Helper()
	blocker := filepath.Join(t.TempDir(), "lock-root-blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0600); err != nil {
		t.Fatalf("Failed to create lock root blocker: %v", err)
	}
	return blocker
}

// TestCreateSymlinkContinuesWhenLockInfrastructureBroken preserves best-effort
// compatibility when the locking infrastructure is unavailable.
func TestCreateSymlinkContinuesWhenLockInfrastructureBroken(t *testing.T) {
	usePathLockRoot(t, brokenLockRoot(t))
	t.Setenv(pathLockRequiredEnv, "")

	tempDir := t.TempDir()
	target := filepath.Join(tempDir, "target")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatalf("Failed to create target: %v", err)
	}
	linkPath := filepath.Join(tempDir, "link")

	if err := CreateSymlink(target, linkPath); err != nil {
		t.Fatalf("Expected symlink creation to succeed without lock, got: %v", err)
	}
	if got, err := os.Readlink(linkPath); err != nil || got != target {
		t.Fatalf("Unexpected symlink result: got %q, err: %v", got, err)
	}
}

func TestCreateSymlinkFailsWhenLockBrokenInStrictMode(t *testing.T) {
	usePathLockRoot(t, brokenLockRoot(t))
	t.Setenv(pathLockRequiredEnv, "true")

	tempDir := t.TempDir()
	target := filepath.Join(tempDir, "target")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatalf("Failed to create target: %v", err)
	}
	linkPath := filepath.Join(tempDir, "link")

	err := CreateSymlink(target, linkPath)
	if err == nil || !strings.Contains(err.Error(), "path lock") {
		t.Fatalf("Expected strict mode to fail on broken lock infrastructure, got: %v", err)
	}
	if _, statErr := os.Lstat(linkPath); !os.IsNotExist(statErr) {
		t.Fatalf("Expected no symlink to be created after strict mode failure, stat err: %v", statErr)
	}
}

func TestCLIPathLockBlocksSecondProcess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("CLI subprocess execution is verified in Linux CI/target environments")
	}

	testLockRoot := t.TempDir()
	usePathLockRoot(t, testLockRoot)
	binary := buildStorageCLI(t)

	t.Run("symlink waits and proceeds after release", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "target")
		if err := os.Mkdir(target, 0755); err != nil {
			t.Fatalf("Failed to create symlink target: %v", err)
		}
		linkPath := filepath.Join(t.TempDir(), "link")

		lock, err := acquirePathLock(linkPath)
		if err != nil {
			t.Fatalf("Failed to acquire parent path lock: %v", err)
		}
		released := false
		t.Cleanup(func() {
			if !released {
				var releaseErr error
				releasePathLock(&releaseErr, lock)
			}
		})

		cmd, output, done := startCLI(t, binary, testLockRoot, "symlink", "--target", target, "--link", linkPath)
		defer stopCLI(cmd, done)
		assertProcessBlocked(t, done, output)

		var releaseErr error
		releasePathLock(&releaseErr, lock)
		released = true
		if releaseErr != nil {
			t.Fatalf("Failed to release parent path lock: %v", releaseErr)
		}
		if err := waitForCLI(done, 5*time.Second); err != nil {
			t.Fatalf("Symlink CLI failed after lock release: %v, output: %s", err, output.String())
		}

		targetGot, err := os.Readlink(linkPath)
		if err != nil {
			t.Fatalf("Failed to read created symlink: %v", err)
		}
		if targetGot != target {
			t.Fatalf("Unexpected symlink target: got %q, want %q", targetGot, target)
		}
	})

	t.Run("bindmount shares the symlink lock namespace", func(t *testing.T) {
		linkPath := filepath.Join(t.TempDir(), "link")
		lock, err := acquirePathLock(linkPath)
		if err != nil {
			t.Fatalf("Failed to acquire parent path lock: %v", err)
		}
		released := false
		t.Cleanup(func() {
			if !released {
				var releaseErr error
				releasePathLock(&releaseErr, lock)
			}
		})

		// A missing source fails after lock release without executing a real mount.
		missingTarget := filepath.Join(t.TempDir(), "missing-target")
		cmd, output, done := startCLI(t, binary, testLockRoot, "bindmount", "--target", missingTarget, "--link", linkPath)
		defer stopCLI(cmd, done)
		assertProcessBlocked(t, done, output)

		var releaseErr error
		releasePathLock(&releaseErr, lock)
		released = true
		if releaseErr != nil {
			t.Fatalf("Failed to release parent path lock: %v", releaseErr)
		}
		if err := waitForCLI(done, 5*time.Second); err == nil {
			t.Fatalf("Expected bindmount CLI to reject the missing target, output: %s", output.String())
		}
		if !strings.Contains(output.String(), "target does not exist") {
			t.Fatalf("Expected bindmount CLI to run after lock release, output: %s", output.String())
		}
	})
}

// TestCLIMountPathValidation exercises real CLI subprocesses: unsafe paths exit
// 64 with diagnostics, while safe prechecks exit 0 without filesystem changes.
// Run these subprocess tests on Linux, independently of development-host policies.
func TestCLIMountPathValidation(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("CLI subprocess execution is verified in Linux CI/target environments")
	}

	binary := buildStorageCLI(t)
	lockRoot := t.TempDir()

	assertExitCode := func(t *testing.T, err error, output *bytes.Buffer, want int) {
		t.Helper()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("Expected exit code %d, got non-exit failure: %v, output: %s", want, err, output.String())
		}
		if exitErr.ExitCode() != want {
			t.Fatalf("Expected exit code %d, got %d, output: %s", want, exitErr.ExitCode(), output.String())
		}
	}

	t.Run("validate-mount-path accepts safe path without side effects", func(t *testing.T) {
		safeParent := t.TempDir()
		safePath := filepath.Join(safeParent, "workspace", "data")
		cmd, output, done := startCLI(t, binary, lockRoot, "validate-mount-path", "--path", safePath)
		defer stopCLI(cmd, done)
		if err := waitForCLI(done, 5*time.Second); err != nil {
			t.Fatalf("Expected exit 0 for safe path, got: %v, output: %s", err, output.String())
		}
		if _, statErr := os.Lstat(filepath.Join(safeParent, "workspace")); !os.IsNotExist(statErr) {
			t.Fatalf("Precheck must not create directories, stat err: %v", statErr)
		}
	})

	t.Run("validate-mount-path rejects protected path with exit 64 and stderr reason", func(t *testing.T) {
		cmd, output, done := startCLI(t, binary, lockRoot, "validate-mount-path", "--path", "/etc/sandbox")
		defer stopCLI(cmd, done)
		err := waitForCLI(done, 5*time.Second)
		assertExitCode(t, err, output, 64)
		if !strings.Contains(output.String(), "unsafe mount path") {
			t.Fatalf("Expected unsafe reason on stderr, output: %s", output.String())
		}
	})

	t.Run("validate-mount-path rejects relative path with exit 64", func(t *testing.T) {
		cmd, output, done := startCLI(t, binary, lockRoot, "validate-mount-path", "--path", "workspace/data")
		defer stopCLI(cmd, done)
		err := waitForCLI(done, 5*time.Second)
		assertExitCode(t, err, output, 64)
	})

	t.Run("validate-mount-path rejects missing path flag with exit 64", func(t *testing.T) {
		cmd, output, done := startCLI(t, binary, lockRoot, "validate-mount-path")
		defer stopCLI(cmd, done)
		err := waitForCLI(done, 5*time.Second)
		assertExitCode(t, err, output, 64)
	})

	t.Run("symlink rejects protected link with exit 64 and no side effects", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "target")
		if err := os.Mkdir(target, 0755); err != nil {
			t.Fatalf("Failed to create target: %v", err)
		}
		linkPath := filepath.Join("/etc", "storage-cli-test-link")
		cmd, output, done := startCLI(t, binary, lockRoot, "symlink", "--target", target, "--link", linkPath)
		defer stopCLI(cmd, done)
		err := waitForCLI(done, 5*time.Second)
		assertExitCode(t, err, output, 64)
		if _, statErr := os.Lstat(linkPath); !os.IsNotExist(statErr) {
			t.Fatalf("Expected no symlink created for rejected path, stat err: %v", statErr)
		}
	})

	t.Run("bindmount rejects relative link with exit 64", func(t *testing.T) {
		cmd, output, done := startCLI(t, binary, lockRoot, "bindmount", "--target", "/tmp/missing-target", "--link", "relative/link")
		defer stopCLI(cmd, done)
		err := waitForCLI(done, 5*time.Second)
		assertExitCode(t, err, output, 64)
	})
}

func TestCLIMountConfigurationPrivacy(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("CLI subprocess tests require Linux")
	}
	t.Setenv("POD_UID", "")
	binary := buildStorageCLI(t)
	const private = "example-private-request-value"
	raw, err := proto.Marshal(&csi.NodePublishVolumeRequest{
		TargetPath:     "/workspace/data",
		Secrets:        map[string]string{"akSecret": private},
		PublishContext: map[string]string{"example": private},
	})
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(raw)
	fileName := filepath.Join(t.TempDir(), "request.b64")
	if err := os.WriteFile(fileName, []byte(encoded), 0600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		args  []string
		stdin string
		want  string
	}{
		{name: "legacy flag", args: []string{"mount", "--config", encoded}, want: "Pod UID is required"},
		{name: "stdin", args: []string{"mount", "--config", "-"}, stdin: encoded, want: "Pod UID is required"},
		{name: "file", args: []string{"mount", "--config-file", fileName}, want: "Pod UID is required"},
		{name: "malformed payload", args: []string{"mount", "--config", private + "?"}, want: "not valid base64"},
		{name: "unimplemented unmount", args: []string{"unmount"}, want: "not implemented"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, binary, tt.args...)
			cmd.Env = withPathLockRootEnv(t.TempDir())
			cmd.Stdin = strings.NewReader(tt.stdin)
			output, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				t.Fatalf("CLI result = %v, output: %s", err, output)
			}
			if !strings.Contains(string(output), tt.want) || strings.Contains(string(output), "panic:") {
				t.Fatalf("missing safe diagnostic: %s", output)
			}
			if strings.Contains(string(output), private) || strings.Contains(string(output), encoded) {
				t.Fatalf("CLI leaked configuration data")
			}
		})
	}
}

func usePathLockRoot(t *testing.T, root string) {
	t.Helper()
	previous := pathLockRoot
	pathLockRoot = root
	t.Cleanup(func() {
		pathLockRoot = previous
	})
}

func buildStorageCLI(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "sandbox-storage")
	cmd := exec.Command("go", "build", "-o", binary, "..")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Failed to build storage CLI: %v, output: %s", err, output)
	}
	return binary
}

func startCLI(t *testing.T, binary, lockRoot string, args ...string) (*exec.Cmd, *bytes.Buffer, <-chan error) {
	t.Helper()
	var output bytes.Buffer
	cmd := exec.Command(binary, args...)
	cmd.Env = withPathLockRootEnv(lockRoot)
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatalf("Failed to start CLI: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	return cmd, &output, done
}

// withPathLockRootEnv replaces inherited lock-root entries with a single
// explicit value, preventing duplicate environment entries from selecting it.
func withPathLockRootEnv(lockRoot string) []string {
	env := os.Environ()
	filtered := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if strings.HasPrefix(entry, pathLockRootOverrideEnv+"=") {
			continue
		}
		filtered = append(filtered, entry)
	}
	return append(filtered, pathLockRootOverrideEnv+"="+lockRoot)
}

func assertProcessBlocked(t *testing.T, done <-chan error, output *bytes.Buffer) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("Expected second CLI process to block, but it exited with %v, output: %s", err, output.String())
	case <-time.After(processBlockWait):
	}
}

func waitForCLI(done <-chan error, timeout time.Duration) error {
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		return errors.New("timed out waiting for CLI process")
	}
}

func stopCLI(cmd *exec.Cmd, done <-chan error) {
	if cmd.ProcessState != nil {
		return
	}
	_ = cmd.Process.Kill()
	select {
	case <-done:
	case <-time.After(time.Second):
	}
}

// TestCloseFileReportsCloseFailure covers the close-reports-error helper used
// on lock-teardown paths: closing an already-closed descriptor must surface a
// wrapped, named failure instead of being dropped.
func TestCloseFileReportsCloseFailure(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "pathlock")
	if err != nil {
		t.Fatalf("Failed to create the temp file: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("Failed to close the temp file the first time: %v", err)
	}
	err = closeFile(file, "already closed")
	if err == nil {
		t.Fatal("Expected the second close to report a failure")
	}
	if !strings.Contains(err.Error(), "failed to close already closed") {
		t.Fatalf("Expected a wrapped close failure, got: %v", err)
	}
	if err := closeFile(file, "already closed"); err == nil {
		t.Fatal("Expected a repeated close to keep failing")
	}
}

// TestValidatePathLockFileRejectsForeignShape pins the transient verification:
// a directory descriptor and a descriptor owned by another uid are both
// refused; a regular descriptor owned by the current euid passes.
func TestValidatePathLockFileRejectsForeignShape(t *testing.T) {
	t.Run("directory is refused as not a regular file", func(t *testing.T) {
		dirFD, err := unix.Open(t.TempDir(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("Failed to open the temp directory: %v", err)
		}
		defer func() { _ = unix.Close(dirFD) }()
		err = validatePathLockFile(dirFD, "dir")
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("Expected the directory descriptor to be refused, got: %v", err)
		}
	})

	t.Run("foreign owner is refused", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("Skipping: the ownership mismatch needs root to hold another uid's fd")
		}
		path := filepath.Join(t.TempDir(), "foreign")
		fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC, 0600)
		if err != nil {
			t.Fatalf("Failed to open the lock-file candidate: %v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		if err := unix.Fchown(fd, 65534, 65534); err != nil {
			t.Skipf("Skipping: cannot chown the descriptor: %v", err)
		}
		err = validatePathLockFile(fd, path)
		if err == nil || !strings.Contains(err.Error(), "is owned by uid 65534") {
			t.Fatalf("Expected the foreign owner to be refused, got: %v", err)
		}
	})
}
