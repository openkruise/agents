//go:build linux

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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/openkruise/agents/pkg/agent-runtime/mountpath"
	"golang.org/x/sys/unix"
)

// unmountForTest is test cleanup only: it keeps t.TempDir() from failing to remove directories still occupied by mounts.
func unmountForTest(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Unmount(path, 0); err != nil {
		if err := syscall.Unmount(path, syscall.MNT_DETACH); err != nil {
			t.Logf("Failed to unmount %s: %v", path, err)
		}
	}
}

func useMountInfoForTest(t *testing.T, mountPoints ...string) {
	t.Helper()

	var content strings.Builder
	for i, mountPoint := range mountPoints {
		fmt.Fprintf(&content, "%d 0 0:1 / %s rw - tmpfs tmpfs rw\n", i+1, mountPoint)
	}
	path := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(path, []byte(content.String()), 0600); err != nil {
		t.Fatalf("Failed to create fake mountinfo: %v", err)
	}

	original := mountInfoPath
	mountInfoPath = path
	t.Cleanup(func() { mountInfoPath = original })
}

func makeMountPointForTest(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mount(path, path, "", syscall.MS_BIND, ""); err != nil {
		t.Skipf("Skipping bind mount test: CAP_SYS_ADMIN is required: %v", err)
	}
	t.Cleanup(func() { unmountForTest(t, path) })
}

// mountOptionsForTest returns the per-mount options of the mount at path in
// the real mountinfo; with multiple entries for one path it takes the last, i.e. the mount at the top of the stack.
func mountOptionsForTest(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatalf("Failed to read mountinfo: %v", err)
	}

	options := ""
	for _, line := range strings.Split(string(content), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		if unescapeMountPath(fields[4]) == path {
			options = fields[5]
		}
	}
	return options
}

// assertMountOption asserts the options list contains the full option name, avoiding substring hits on option names.
func assertMountOption(t *testing.T, options, option, path string) {
	t.Helper()
	if !strings.Contains(","+options+",", ","+option+",") {
		t.Errorf("Expected mount option %q on %s, actual options: %s", option, path, options)
	}
}

// TestCreateBindMountValidation tests parameter validation which needs no privilege
func TestCreateBindMountValidation(t *testing.T) {
	tempDir := t.TempDir()

	t.Run("Return error when target doesn't exist", func(t *testing.T) {
		err := CreateBindMount(filepath.Join(tempDir, "nonexistent_dir"), filepath.Join(tempDir, "link_dir"))

		if err == nil {
			t.Error("Expected error but got none")
			return
		}
		if !strings.Contains(err.Error(), "target does not exist:") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
		if !errors.Is(err, ErrBindMountTargetNotReady) {
			t.Errorf("Expected target-not-ready error, actual: %v", err)
		}
	})

	t.Run("Return target-not-ready when target is an ordinary directory", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "ordinary_source")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		useMountInfoForTest(t)

		linkPath := filepath.Join(tempDir, "ordinary_source_link")
		err := CreateBindMount(sourceDir, linkPath)

		if !errors.Is(err, ErrBindMountTargetNotReady) {
			t.Fatalf("Expected target-not-ready error, actual: %v", err)
		}
		if _, statErr := os.Lstat(linkPath); !os.IsNotExist(statErr) {
			t.Errorf("Link path must not be created before target becomes a mount point, err: %v", statErr)
		}
	})

	t.Run("Return error when target is not a directory", func(t *testing.T) {
		filePath := filepath.Join(tempDir, "target_file.txt")
		if err := os.WriteFile(filePath, []byte("test content"), 0644); err != nil {
			t.Fatalf("Failed to create test file: %v", err)
		}

		err := CreateBindMount(filePath, filepath.Join(tempDir, "link_dir"))

		if err == nil {
			t.Error("Expected error but got none")
			return
		}
		if !strings.Contains(err.Error(), "target is not a directory:") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
		// A non-directory target is a caller-fixable path error: the invalid-path
		// sentinel (exit 6) plus the umbrella keeps umbrella-only callers terminal.
		if !errors.Is(err, ErrBindMountInvalidPath) {
			t.Errorf("Expected invalid path error, actual: %v", err)
		}
		if !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Errorf("Expected permanent error, actual: %v", err)
		}
	})

	t.Run("Return invalid path error when target is a symlink", func(t *testing.T) {
		realDir := filepath.Join(tempDir, "target_symlink_real")
		if err := os.Mkdir(realDir, 0755); err != nil {
			t.Fatalf("Failed to create real target directory: %v", err)
		}
		targetLink := filepath.Join(tempDir, "target_symlink")
		if err := os.Symlink(realDir, targetLink); err != nil {
			t.Fatalf("Failed to create target symlink: %v", err)
		}

		err := CreateBindMount(targetLink, filepath.Join(tempDir, "link_for_symlink_target"))

		if !errors.Is(err, ErrBindMountInvalidPath) {
			t.Fatalf("Expected invalid path error, actual: %v", err)
		}
		if !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Fatalf("Expected permanent error, actual: %v", err)
		}
		if !strings.Contains(err.Error(), "target is a symlink") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
		// Must not degrade to transient: following the symlink would make the exact mountinfo match never hit, burning the retry budget.
		if errors.Is(err, ErrBindMountTargetNotReady) {
			t.Errorf("Symlink target must not be classified as target-not-ready: %v", err)
		}
	})

	t.Run("Return invalid path error when target exceeds path bounds", func(t *testing.T) {
		// The entry bounds check rejects an oversized target (exit 6) before any
		// normalization or filesystem work, and it must not degrade to target-not-ready (exit 3).
		err := CreateBindMount(strings.Repeat("a", 4096), filepath.Join(tempDir, "link_bounded_target"))

		if !errors.Is(err, ErrBindMountInvalidPath) {
			t.Fatalf("Expected invalid path error, actual: %v", err)
		}
		if errors.Is(err, ErrBindMountTargetNotReady) {
			t.Fatalf("Oversized target must not be classified as target-not-ready: %v", err)
		}
	})

	t.Run("Return invalid path error when link exceeds path bounds", func(t *testing.T) {
		// A link over the PATH_MAX byte limit (4096) is refused at the entry too; both paths are treated alike.
		err := CreateBindMount(filepath.Join(tempDir, "bounded_target"), "/"+strings.Repeat("a", 4095))

		if !errors.Is(err, ErrBindMountInvalidPath) {
			t.Fatalf("Expected invalid path error, actual: %v", err)
		}
	})

	t.Run("Return unsafe error when link path is filesystem root", func(t *testing.T) {
		err := CreateBindMount(tempDir, "/")

		if err == nil {
			t.Error("Expected error but got none")
			return
		}
		// The filesystem root is a path-policy violation, not a plain permanent failure: keep the unsafe classification so the CLI maps exit 64.
		if !errors.Is(err, mountpath.ErrUnsafeMountPath) {
			t.Errorf("Expected unsafe mount path error, actual: %v", err)
		}
	})

	t.Run("Return unsafe error when link path is relative", func(t *testing.T) {
		// Entry validation refuses before the target check; reproducible without mountinfo.
		err := CreateBindMount(tempDir, "relative/link")

		if !errors.Is(err, mountpath.ErrUnsafeMountPath) {
			t.Fatalf("Expected unsafe mount path error, actual: %v", err)
		}
		// A relative path has no assertable absolute location; refusal before normalization is enough.
		if errors.Is(err, ErrBindMountPermanentFailure) {
			t.Fatalf("Unsafe path must not be classified as permanent bind mount failure: %v", err)
		}
	})

	t.Run("Return unsafe error when link path overlaps PATH entry", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_for_path_link")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		useMountInfoForTest(t, sourceDir)
		pathDir := filepath.Join(tempDir, "path-entry")
		if err := os.Mkdir(pathDir, 0755); err != nil {
			t.Fatalf("Failed to create PATH directory: %v", err)
		}
		t.Setenv("PATH", pathDir)

		err := CreateBindMount(sourceDir, filepath.Join(pathDir, "data"))

		if !errors.Is(err, mountpath.ErrUnsafeMountPath) {
			t.Fatalf("Expected unsafe mount path error, actual: %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(pathDir, "data")); !os.IsNotExist(statErr) {
			t.Errorf("Link path must not be created after policy rejection, err: %v", statErr)
		}
	})

	t.Run("Unsafe link is rejected before target readiness", func(t *testing.T) {
		// A missing target would normally trigger target-not-ready (exit 3),
		// but an unsafe link must be refused as a policy violation first (exit 64), without creating the link.
		linkPath := filepath.Join(tempDir, "workspace", "unsafe_link")
		t.Setenv("PATH", filepath.Join(tempDir, "workspace"))
		err := CreateBindMount(filepath.Join(tempDir, "missing-target"), linkPath)

		if !errors.Is(err, mountpath.ErrUnsafeMountPath) {
			t.Fatalf("Expected unsafe mount path to take precedence, actual: %v", err)
		}
		if errors.Is(err, ErrBindMountTargetNotReady) {
			t.Fatalf("Unsafe path must take precedence over target-not-ready: %v", err)
		}
		if _, statErr := os.Lstat(linkPath); !os.IsNotExist(statErr) {
			t.Errorf("Link path must not be created before policy passes, err: %v", statErr)
		}
	})

	t.Run("Return error when link path exists as a non-directory", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_for_file_link")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		useMountInfoForTest(t, sourceDir)
		linkPath := filepath.Join(tempDir, "link_file.txt")
		if err := os.WriteFile(linkPath, []byte("test content"), 0644); err != nil {
			t.Fatalf("Failed to create test file: %v", err)
		}

		err := CreateBindMount(sourceDir, linkPath)

		if err == nil {
			t.Error("Expected error but got none")
			return
		}
		if !strings.Contains(err.Error(), "link path exists as a non-directory:") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
		if !errors.Is(err, ErrBindMountInvalidPath) {
			t.Errorf("Expected invalid path error, actual: %v", err)
		}
		if !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Errorf("Expected permanent error, actual: %v", err)
		}
	})

	t.Run("Return error when link path exists as a symlink", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_for_symlink_link")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		useMountInfoForTest(t, sourceDir)
		// Simulate a previous symlink-mode publish now switching to bind_mount mode: a symlink must not be treated as a mount point.
		linkPath := filepath.Join(tempDir, "link_existing_symlink")
		if err := os.Symlink(sourceDir, linkPath); err != nil {
			t.Fatalf("Failed to create existing symlink: %v", err)
		}

		err := CreateBindMount(sourceDir, linkPath)

		if err == nil {
			t.Error("Expected error but got none")
			return
		}
		if !strings.Contains(err.Error(), "cannot be used as bind mount point:") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
		if !errors.Is(err, ErrBindMountInvalidPath) {
			t.Errorf("Expected invalid path error, actual: %v", err)
		}
		if !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Errorf("Expected permanent error, actual: %v", err)
		}
	})
}

// TestValidateBindMountPathBounds covers both the component and byte bounds:
// an over-limit path must carry the invalid-path sentinel (CLI exit 6)
// together with the umbrella; the byte limit is Linux's PATH_MAX, fixed at 4096.
func TestValidateBindMountPathBounds(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{
			name:    "128 components is within the limit",
			path:    "/" + strings.Repeat("c/", 127) + "c",
			wantErr: false,
		},
		{
			name:    "129 components exceeds the limit",
			path:    "/" + strings.Repeat("c/", 128) + "c",
			wantErr: true,
		},
		{
			name:    "4095 bytes is within the limit",
			path:    strings.Repeat("a", 4095),
			wantErr: false,
		},
		{
			name:    "4096 bytes reaches the byte limit",
			path:    strings.Repeat("a", 4096),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateBindMountPathBounds(tt.path)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateBindMountPathBounds(%d bytes) error = %v, wantErr %v", len(tt.path), err, tt.wantErr)
			}
			if tt.wantErr {
				// The specific sentinel comes first with the umbrella behind it, so umbrella-only callers still treat it as terminal.
				if !errors.Is(err, ErrBindMountInvalidPath) {
					t.Errorf("Expected invalid path error, actual: %v", err)
				}
				if !errors.Is(err, ErrBindMountPermanentFailure) {
					t.Errorf("Expected permanent umbrella error, actual: %v", err)
				}
			}
		})
	}
}

// TestClassifyPrepareError pins the errno classification bounds of the
// mount-point prepare phase: ENOTDIR/ELOOP are definite path-shape errors
// classified as invalid path (exit 6); EPERM/EACCES/EROFS as permission
// (exit 4). EEXIST is deliberately unclassified: resolveLinkAt uses it for
// situations such as dangling parent symlinks that may recover with the
// environment, so it must stay a plain permanent failure (exit 2).
func TestClassifyPrepareError(t *testing.T) {
	tests := []struct {
		name     string
		errno    error
		want     error
		wantAlso error
	}{
		{name: "ENOTDIR is an invalid path failure", errno: unix.ENOTDIR, want: ErrBindMountInvalidPath, wantAlso: ErrBindMountPermanentFailure},
		{name: "ELOOP is an invalid path failure", errno: unix.ELOOP, want: ErrBindMountInvalidPath, wantAlso: ErrBindMountPermanentFailure},
		{name: "EPERM is a permission failure", errno: unix.EPERM, want: ErrBindMountPermission, wantAlso: ErrBindMountPermanentFailure},
		{name: "EACCES is a permission failure", errno: unix.EACCES, want: ErrBindMountPermission, wantAlso: ErrBindMountPermanentFailure},
		{name: "EROFS is a permission failure", errno: unix.EROFS, want: ErrBindMountPermission, wantAlso: ErrBindMountPermanentFailure},
		{name: "EEXIST stays a plain permanent failure", errno: unix.EEXIST, want: ErrBindMountPermanentFailure},
		{name: "ENOMEM stays a plain permanent failure", errno: unix.ENOMEM, want: ErrBindMountPermanentFailure},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Wrap in the real shape: prepare-phase errnos arrive via os.PathError,
			// so classification must match along the wrap chain, not just the top.
			wrapped := &os.PathError{Op: "mkdir", Path: "/some/link", Err: tt.errno}
			err := classifyPrepareError(fmt.Errorf("failed to create bind mount point: %w", wrapped))

			if !errors.Is(err, tt.want) {
				t.Fatalf("Expected %v to classify as %v, actual: %v", tt.errno, tt.want, err)
			}
			if tt.wantAlso != nil && !errors.Is(err, tt.wantAlso) {
				t.Fatalf("Expected the %v verdict to also carry %v, actual: %v", tt.want, tt.wantAlso, err)
			}
			if tt.wantAlso == nil {
				// An unclassified errno must not carry any specific sentinel, or the exit code would be wrongly collapsed.
				if errors.Is(err, ErrBindMountInvalidPath) || errors.Is(err, ErrBindMountPermission) {
					t.Fatalf("Expected %v to stay unsplit, got: %v", tt.errno, err)
				}
			}
		})
	}
}

// TestOpenBindMountPointPathClassification verifies that prepare-phase
// path-shape failures really carry the invalid-path sentinel: when an
// intermediate component is a regular file, walkExistingDir reports ENOTDIR.
// Entry policy validation would intercept such paths first (exit 64); what
// reaches here is the race window where the path is replaced after the
// under-lock recheck, so this tests openBindMountPoint directly, without
// root or the mount table.
func TestOpenBindMountPointPathClassification(t *testing.T) {
	tempDir := t.TempDir()
	fileComponent := filepath.Join(tempDir, "regular_file_component")
	if err := os.WriteFile(fileComponent, []byte("not a directory"), 0644); err != nil {
		t.Fatalf("Failed to create regular file: %v", err)
	}

	_, err := openBindMountPoint(filepath.Join(fileComponent, "child"))

	if err == nil {
		t.Fatal("Expected an error but got none")
	}
	if !errors.Is(err, ErrBindMountInvalidPath) {
		t.Fatalf("Expected invalid path error, actual: %v", err)
	}
	if !errors.Is(err, ErrBindMountPermanentFailure) {
		t.Fatalf("Expected permanent umbrella error, actual: %v", err)
	}
}

// TestCreateBindMount tests the real bind mount behaviour, it requires root privilege
// TestCreateBindMount_MountErrnoClassification pins the classification bounds
// of mount(2) failures: each errno class's sentinel decides the CLI exit code
// and whether the caller retries or treats it as terminal. EROFS must join
// EPERM/EACCES in the permission class: in a read-only mount namespace
// mount(2) reports exactly EROFS; letting it fall to default would burn the
// retry budget on a doomed attach with an unclassified error.
func TestCreateBindMount_MountErrnoClassification(t *testing.T) {
	tempDir := t.TempDir()
	target := filepath.Join(tempDir, "target")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatalf("Failed to create target directory: %v", err)
	}
	// Make the prechecks believe target is already a mount point, pushing the case to the mount(2) step.
	useMountInfoForTest(t, target)

	tests := []struct {
		name     string
		errno    error
		want     error
		wantAlso error
	}{
		{name: "ENOENT is target not ready", errno: syscall.ENOENT, want: ErrBindMountTargetNotReady},
		{name: "EPERM is a permission failure", errno: syscall.EPERM, want: ErrBindMountPermission, wantAlso: ErrBindMountPermanentFailure},
		{name: "EACCES is a permission failure", errno: syscall.EACCES, want: ErrBindMountPermission, wantAlso: ErrBindMountPermanentFailure},
		{name: "EROFS is a permission failure", errno: syscall.EROFS, want: ErrBindMountPermission, wantAlso: ErrBindMountPermanentFailure},
		{name: "ENOTDIR stays a plain permanent failure", errno: syscall.ENOTDIR, want: ErrBindMountPermanentFailure},
		{name: "EINVAL is an invalid path failure", errno: syscall.EINVAL, want: ErrBindMountInvalidPath, wantAlso: ErrBindMountPermanentFailure},
		{name: "ENOMEM stays retryable", errno: syscall.ENOMEM},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := createMountFn
			createMountFn = func(string, string, string, uintptr, string) error { return tt.errno }
			t.Cleanup(func() { createMountFn = original })

			// A distinct link name per case: CreateBindMount really creates the link
			// directory, and reusing a name would hit the idempotency or occupancy branch.
			link := filepath.Join(tempDir, strings.ReplaceAll(t.Name(), "/", "_"))
			err := CreateBindMount(target, link)

			if tt.want == nil {
				if err == nil {
					t.Fatal("Expected an error but got none")
				}
				if errors.Is(err, ErrBindMountPermission) || errors.Is(err, ErrBindMountPermanentFailure) ||
					errors.Is(err, ErrBindMountTargetNotReady) {
					t.Fatalf("Expected %v to stay unclassified, got: %v", tt.errno, err)
				}
				return
			}
			if !errors.Is(err, tt.want) {
				t.Fatalf("Expected %v to classify as %v, actual: %v", tt.errno, tt.want, err)
			}
			if tt.wantAlso != nil && !errors.Is(err, tt.wantAlso) {
				t.Fatalf("Expected the %v verdict to also carry %v, actual: %v", tt.want, tt.wantAlso, err)
			}
		})
	}
}

func TestCreateBindMount(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("Skipping bind mount test: root privilege (CAP_SYS_ADMIN) is required")
	}

	tempDir := t.TempDir()

	t.Run("Successfully bind mount directory", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_dir")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		if err := os.WriteFile(filepath.Join(sourceDir, "data.txt"), []byte("hello"), 0644); err != nil {
			t.Fatalf("Failed to create source file: %v", err)
		}
		makeMountPointForTest(t, sourceDir)

		// The link directory does not exist and should be created automatically.
		linkPath := filepath.Join(tempDir, "link_dir")

		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Fatalf("Failed to create bind mount: %v", err)
		}
		defer unmountForTest(t, linkPath)

		// The target's files should be visible through the link.
		content, err := os.ReadFile(filepath.Join(linkPath, "data.txt"))
		if err != nil {
			t.Errorf("Cannot read file through bind mount: %v", err)
			return
		}
		if string(content) != "hello" {
			t.Errorf("Incorrect file content through bind mount, expected: hello, actual: %s", string(content))
		}

		// The link must be a real directory, not a symlink.
		stat, err := os.Lstat(linkPath)
		if err != nil {
			t.Errorf("Cannot get link status: %v", err)
			return
		}
		if stat.Mode()&os.ModeSymlink != 0 {
			t.Error("Bind mount point should not be a symlink")
		}

		isMount, err := isMountPoint(linkPath)
		if err != nil {
			t.Errorf("Failed to check mount point: %v", err)
			return
		}
		if !isMount {
			t.Errorf("Expected %s to be a mount point", linkPath)
		}
	})

	t.Run("Return success when already bind mounted", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_dir_idempotent")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		makeMountPointForTest(t, sourceDir)
		linkPath := filepath.Join(tempDir, "link_dir_idempotent")

		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Fatalf("Failed to create bind mount at first time: %v", err)
		}
		defer unmountForTest(t, linkPath)

		// The second call should recognize the existing mount and return without stacking.
		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Errorf("Expected success on second bind mount but got error: %v", err)
			return
		}

		mounted, err := isBindMounted(sourceDir, linkPath)
		if err != nil {
			t.Errorf("Failed to check bind mount: %v", err)
			return
		}
		if !mounted {
			t.Error("Expected link path to be reported as already bind mounted")
		}
	})

	t.Run("Re-harden an existing bind mount that lost nosuid and nodev", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_reharden")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		makeMountPointForTest(t, sourceDir)

		linkPath := filepath.Join(tempDir, "link_reharden")
		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Fatalf("Expected the first bind mount to succeed, actual: %v", err)
		}
		defer unmountForTest(t, linkPath)

		// MS_REMOUNT resets per-mount flags to the given set; passing an empty set
		// here actively wipes nosuid/nodev, simulating "attributes changed after the mount was created".
		if err := syscall.Mount("", linkPath, "",
			syscall.MS_REMOUNT|syscall.MS_BIND, ""); err != nil {
			t.Skipf("Skipping: cannot reset the mount flags: %v", err)
		}
		if options := mountOptionsForTest(t, linkPath); strings.Contains(options, "nosuid") {
			t.Skipf("Skipping: this kernel keeps nosuid across a bare remount, options: %s", options)
		}

		// The idempotency hit must repair it instead of returning as already done.
		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Fatalf("Expected the replay to re-harden the existing mount, actual: %v", err)
		}
		options := mountOptionsForTest(t, linkPath)
		assertMountOption(t, options, "nosuid", linkPath)
		assertMountOption(t, options, "nodev", linkPath)
	})

	t.Run("Restore read-only on an existing bind mount", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_restore_ro")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		makeMountPointForTest(t, sourceDir)
		// Simulate a readOnly: true storage volume.
		if err := syscall.Mount("", sourceDir, "",
			syscall.MS_REMOUNT|syscall.MS_BIND|syscall.MS_RDONLY, ""); err != nil {
			t.Skipf("Skipping: cannot remount the source read-only: %v", err)
		}

		linkPath := filepath.Join(tempDir, "link_restore_ro")
		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Fatalf("Expected the first bind mount to succeed, actual: %v", err)
		}
		defer unmountForTest(t, linkPath)

		// Make the link writable: nosuid/nodev remain, so mountTreeState still
		// reports "hardened"; only restoreInheritedAccessFlags can catch this drift.
		if err := syscall.Mount("", linkPath, "",
			syscall.MS_REMOUNT|syscall.MS_BIND|syscall.MS_NOSUID|syscall.MS_NODEV, ""); err != nil {
			t.Skipf("Skipping: cannot remount the link writable: %v", err)
		}
		if options := mountOptionsForTest(t, linkPath); strings.Contains(","+options+",", ",ro,") {
			t.Skipf("Skipping: this kernel keeps ro across a bare remount, options: %s", options)
		}

		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Fatalf("Expected the replay to restore the read-only attribute, actual: %v", err)
		}
		assertMountOption(t, mountOptionsForTest(t, linkPath), "ro", linkPath)
	})

	t.Run("Classify a permission failure while restoring the inherited attributes", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_restore_denied")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		makeMountPointForTest(t, sourceDir)
		if err := syscall.Mount("", sourceDir, "",
			syscall.MS_REMOUNT|syscall.MS_BIND|syscall.MS_RDONLY, ""); err != nil {
			t.Skipf("Skipping: cannot remount the source read-only: %v", err)
		}

		linkPath := filepath.Join(tempDir, "link_restore_denied")
		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Fatalf("Expected the first bind mount to succeed, actual: %v", err)
		}
		defer unmountForTest(t, linkPath)

		// Wipe ro so the replay enters the restore-inherited-attributes path.
		if err := syscall.Mount("", linkPath, "",
			syscall.MS_REMOUNT|syscall.MS_BIND|syscall.MS_NOSUID|syscall.MS_NODEV, ""); err != nil {
			t.Skipf("Skipping: cannot remount the link writable: %v", err)
		}
		if options := mountOptionsForTest(t, linkPath); strings.Contains(","+options+",", ",ro,") {
			t.Skipf("Skipping: this kernel keeps ro across a bare remount, options: %s", options)
		}

		// Missing permission will not improve with replays: classify as permanent instead of letting the caller burn its retry budget.
		originalMount := remountMountFn
		remountMountFn = func(string, string, string, uintptr, string) error { return unix.EPERM }
		t.Cleanup(func() { remountMountFn = originalMount })

		err := CreateBindMount(sourceDir, linkPath)
		if !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Fatalf("Expected a permission failure to be permanent, actual: %v", err)
		}
		// The specific sentinel makes the CLI report exit 4 instead of the plain exit 2; the wording only checks the failure came from the restore step.
		if !errors.Is(err, ErrBindMountPermission) {
			t.Errorf("Expected the permission sentinel, actual: %v", err)
		}
		if !strings.Contains(err.Error(), "failed to restore the inherited attributes") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
		// The existing mount was not created by this request: failure must not roll it back.
		if isMount, mountErr := isMountPoint(linkPath); mountErr != nil || !isMount {
			t.Errorf("Expected the existing mount to survive a failed replay, isMount: %v, err: %v", isMount, mountErr)
		}
	})

	t.Run("Bind mount over non-empty directory shadows original content", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_dir_shadow")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		if err := os.WriteFile(filepath.Join(sourceDir, "from_target.txt"), []byte("target"), 0644); err != nil {
			t.Fatalf("Failed to create source file: %v", err)
		}
		makeMountPointForTest(t, sourceDir)

		linkPath := filepath.Join(tempDir, "link_dir_non_empty")
		if err := os.Mkdir(linkPath, 0755); err != nil {
			t.Fatalf("Failed to create link directory: %v", err)
		}
		existingFile := filepath.Join(linkPath, "existing.txt")
		if err := os.WriteFile(existingFile, []byte("existing"), 0644); err != nil {
			t.Fatalf("Failed to create existing file: %v", err)
		}

		// A non-empty directory only warns, never blocks.
		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Fatalf("Expected success on non-empty link directory but got error: %v", err)
		}

		if _, err := os.Stat(existingFile); !os.IsNotExist(err) {
			t.Errorf("Expected original content to be shadowed after bind mount, err: %v", err)
		}
		if _, err := os.Stat(filepath.Join(linkPath, "from_target.txt")); err != nil {
			t.Errorf("Expected target content to be visible after bind mount, err: %v", err)
		}

		unmountForTest(t, linkPath)

		// After umount the original contents should be visible again, proving the bind mount did not destroy data.
		if _, err := os.Stat(existingFile); err != nil {
			t.Errorf("Expected original content to be visible again after umount, err: %v", err)
		}
	})

	t.Run("Reject link occupied by a different mount", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_occupied")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		makeMountPointForTest(t, sourceDir)

		linkPath := filepath.Join(tempDir, "link_occupied")
		if err := os.Mkdir(linkPath, 0755); err != nil {
			t.Fatalf("Failed to create link directory: %v", err)
		}
		// Pre-mount a tmpfs unrelated to target on the link, simulating an already-occupied destination.
		if err := syscall.Mount("tmpfs", linkPath, "tmpfs", 0, ""); err != nil {
			t.Skipf("Skipping: CAP_SYS_ADMIN is required: %v", err)
		}
		defer unmountForTest(t, linkPath)

		err := CreateBindMount(sourceDir, linkPath)

		// A link occupied by another mount is a caller-fixable path error: invalid-path class (exit 6).
		if !errors.Is(err, ErrBindMountInvalidPath) {
			t.Fatalf("Expected invalid path error, actual: %v", err)
		}
		if !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Fatalf("Expected permanent error, actual: %v", err)
		}
		if !strings.Contains(err.Error(), "already a mount point for a different target") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
		// The refusal must not stack another layer on the existing mount.
		if options := mountOptionsForTest(t, linkPath); strings.Contains(options, "nosuid") {
			t.Errorf("Occupied link must not be overmounted, actual options: %s", options)
		}
	})

	t.Run("Harden bind mount with nosuid and nodev", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_hardened")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		makeMountPointForTest(t, sourceDir)

		linkPath := filepath.Join(tempDir, "link_hardened")
		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Fatalf("Failed to create bind mount: %v", err)
		}
		defer unmountForTest(t, linkPath)

		// The source mount carries suid/dev; the new mount must not bring them onto the user path.
		options := mountOptionsForTest(t, linkPath)
		assertMountOption(t, options, "nosuid", linkPath)
		assertMountOption(t, options, "nodev", linkPath)
	})

	t.Run("Preserve read-only attribute inherited from source", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_readonly")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		if err := os.WriteFile(filepath.Join(sourceDir, "data.txt"), []byte("hello"), 0644); err != nil {
			t.Fatalf("Failed to create source file: %v", err)
		}
		makeMountPointForTest(t, sourceDir)
		// Make the source mount read-only, simulating a CSI read-only publish.
		if err := syscall.Mount("", sourceDir, "",
			syscall.MS_REMOUNT|syscall.MS_BIND|syscall.MS_RDONLY, ""); err != nil {
			t.Skipf("Skipping: cannot remount source read-only: %v", err)
		}

		linkPath := filepath.Join(tempDir, "link_readonly")
		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Fatalf("Failed to create bind mount: %v", err)
		}
		defer unmountForTest(t, linkPath)

		// Hardening must not drop the read-only attribute inherited from the source mount.
		options := mountOptionsForTest(t, linkPath)
		assertMountOption(t, options, "ro", linkPath)
		assertMountOption(t, options, "nosuid", linkPath)
		assertMountOption(t, options, "nodev", linkPath)
	})

	t.Run("Roll back the mount when hardening fails", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_harden_failure")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		makeMountPointForTest(t, sourceDir)

		originalHarden := hardenBindMountFn
		hardenBindMountFn = func(int, string) error {
			return errors.New("injected hardening failure")
		}
		t.Cleanup(func() { hardenBindMountFn = originalHarden })

		linkPath := filepath.Join(tempDir, "link_harden_failure")
		err := CreateBindMount(sourceDir, linkPath)

		if err == nil {
			t.Fatal("Expected the injected hardening failure to be reported")
		}
		if !strings.Contains(err.Error(), "injected hardening failure") {
			t.Fatalf("Incorrect error message, actual: %s", err.Error())
		}
		// Rollback must tear down the just-created mount; no leftover in mountinfo.
		isMount, mountErr := isMountPoint(linkPath)
		if mountErr != nil {
			t.Fatalf("Failed to check mount point: %v", mountErr)
		}
		if isMount {
			t.Error("Expected no residual mount after a failed hardening")
		}
	})

	t.Run("Fall back to remount when mount_setattr is unavailable", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_remount_fallback")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		makeMountPointForTest(t, sourceDir)

		// Simulate an old kernel or seccomp blocking mount_setattr: hardening must fall back to MS_REMOUNT.
		originalSetattr := mountSetattrFn
		mountSetattrFn = func(int, string, uint, *unix.MountAttr) error { return unix.ENOSYS }
		t.Cleanup(func() { mountSetattrFn = originalSetattr })

		linkPath := filepath.Join(tempDir, "link_remount_fallback")
		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Fatalf("Expected the remount fallback to succeed, actual: %v", err)
		}
		defer unmountForTest(t, linkPath)

		options := mountOptionsForTest(t, linkPath)
		assertMountOption(t, options, "nosuid", linkPath)
		assertMountOption(t, options, "nodev", linkPath)
	})

	t.Run("Refuse recursive hardening without mount_setattr", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_nested")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		makeMountPointForTest(t, sourceDir)
		subDir := filepath.Join(sourceDir, "sub")
		if err := os.Mkdir(subDir, 0755); err != nil {
			t.Fatalf("Failed to create nested directory: %v", err)
		}
		if err := syscall.Mount("tmpfs", subDir, "tmpfs", 0, ""); err != nil {
			t.Skipf("Skipping: CAP_SYS_ADMIN is required: %v", err)
		}
		defer unmountForTest(t, subDir)

		originalSetattr := mountSetattrFn
		mountSetattrFn = func(int, string, uint, *unix.MountAttr) error { return unix.ENOSYS }
		t.Cleanup(func() { mountSetattrFn = originalSetattr })

		// MS_REMOUNT only changes the top mount; nested mounts would be silently missed: refuse instead of half-hardening.
		linkPath := filepath.Join(tempDir, "link_nested")
		err := CreateBindMount(sourceDir, linkPath)
		if err == nil {
			t.Fatal("Expected recursive hardening to be refused without mount_setattr")
		}
		if !strings.Contains(err.Error(), "cannot recursively harden") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
		// Kernel-capability verdict: retrying will not grow mount_setattr; must be permanent.
		if !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Errorf("Expected a permanent classification, actual: %v", err)
		}

		isMount, mountErr := isMountPoint(linkPath)
		if mountErr != nil {
			t.Fatalf("Failed to check mount point: %v", mountErr)
		}
		if isMount {
			t.Error("Expected no residual mount after a refused hardening")
		}
	})

	t.Run("Harden the pinned mount when the link is renamed before the remount", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_remount_renamed")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		makeMountPointForTest(t, sourceDir)

		baseDir := filepath.Join(tempDir, "remount_base")
		if err := os.Mkdir(baseDir, 0755); err != nil {
			t.Fatalf("Failed to create link parent: %v", err)
		}
		linkPath := filepath.Join(baseDir, "link")
		movedBaseDir := filepath.Join(tempDir, "remount_base_moved")
		t.Cleanup(func() {
			unmountForTest(t, filepath.Join(movedBaseDir, "link"))
			unmountForTest(t, linkPath)
		})

		// Force the MS_REMOUNT fallback and rename the link's parent before the
		// remount: a path-based remount would fail because the old path is gone, while an fd-based remount still acts on the same mount.
		originalSetattr := mountSetattrFn
		mountSetattrFn = func(int, string, uint, *unix.MountAttr) error { return unix.ENOSYS }
		t.Cleanup(func() { mountSetattrFn = originalSetattr })

		originalMount := remountMountFn
		renamed := false
		remountMountFn = func(source, target, fstype string, flags uintptr, data string) error {
			if !renamed {
				renamed = true
				if err := os.Rename(baseDir, movedBaseDir); err != nil {
					t.Fatalf("Failed to rename the link parent: %v", err)
				}
			}
			return originalMount(source, target, fstype, flags, data)
		}
		t.Cleanup(func() { remountMountFn = originalMount })

		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Fatalf("Expected hardening through the pinned descriptor to succeed, actual: %v", err)
		}
		if !renamed {
			t.Fatal("Expected the remount path to be exercised")
		}

		// The mount moved with the parent rename; hardening must still act on it.
		movedLink := filepath.Join(movedBaseDir, "link")
		options := mountOptionsForTest(t, movedLink)
		assertMountOption(t, options, "nosuid", movedLink)
		assertMountOption(t, options, "nodev", movedLink)
	})

	t.Run("Retry the remount without advisory flags when inherited flags are rejected", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_remount_retry")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		makeMountPointForTest(t, sourceDir)

		originalSetattr := mountSetattrFn
		mountSetattrFn = func(int, string, uint, *unix.MountAttr) error { return unix.ENOSYS }
		t.Cleanup(func() { mountSetattrFn = originalSetattr })

		// First call simulates the kernel rejecting the inherited combination; the second lets the real remount through.
		originalMount := remountMountFn
		calls := 0
		var lastFlags uintptr
		remountMountFn = func(source, target, fstype string, flags uintptr, data string) error {
			calls++
			lastFlags = flags
			if calls == 1 {
				return unix.EINVAL
			}
			return originalMount(source, target, fstype, flags, data)
		}
		t.Cleanup(func() { remountMountFn = originalMount })

		linkPath := filepath.Join(tempDir, "link_remount_retry")
		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Fatalf("Expected the minimal-flag retry to succeed, actual: %v", err)
		}
		defer unmountForTest(t, linkPath)

		if calls != 2 {
			t.Fatalf("Expected exactly one retry, actual remount calls: %d", calls)
		}
		if lastFlags&remountAdvisoryFlags != 0 {
			t.Errorf("Expected the retry to drop the advisory flags, actual flags: %#x", lastFlags)
		}
		if lastFlags&hardenRemountBaseFlags != hardenRemountBaseFlags {
			t.Errorf("Expected the retry to keep the hardening flags, actual flags: %#x", lastFlags)
		}
		options := mountOptionsForTest(t, linkPath)
		assertMountOption(t, options, "nosuid", linkPath)
		assertMountOption(t, options, "nodev", linkPath)
	})

	t.Run("Keep a read-only source read-only when the remount is retried", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_remount_readonly")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		makeMountPointForTest(t, sourceDir)
		// Make the source mount read-only, simulating a readOnly: true storage volume.
		if err := syscall.Mount("", sourceDir, "",
			syscall.MS_REMOUNT|syscall.MS_BIND|syscall.MS_RDONLY, ""); err != nil {
			t.Skipf("Skipping: cannot remount source read-only: %v", err)
		}

		originalSetattr := mountSetattrFn
		mountSetattrFn = func(int, string, uint, *unix.MountAttr) error { return unix.ENOSYS }
		t.Cleanup(func() { mountSetattrFn = originalSetattr })

		// First call simulates the kernel rejecting the inherited combination; the second lets the real remount through.
		originalMount := remountMountFn
		calls := 0
		var lastFlags uintptr
		remountMountFn = func(source, target, fstype string, flags uintptr, data string) error {
			calls++
			lastFlags = flags
			if calls == 1 {
				return unix.EINVAL
			}
			return originalMount(source, target, fstype, flags, data)
		}
		t.Cleanup(func() { remountMountFn = originalMount })

		linkPath := filepath.Join(tempDir, "link_remount_readonly")
		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Fatalf("Expected the retry to harden a read-only source, actual: %v", err)
		}
		defer unmountForTest(t, linkPath)

		if calls != 2 {
			t.Fatalf("Expected exactly one retry, actual remount calls: %d", calls)
		}
		// The degraded path must not open a read-only volume up to writable.
		if lastFlags&unix.MS_RDONLY == 0 {
			t.Errorf("The retry dropped MS_RDONLY and would publish a writable view, actual flags: %#x", lastFlags)
		}
		if lastFlags&unix.MS_NOSUID == 0 || lastFlags&unix.MS_NODEV == 0 {
			t.Errorf("The retry must still harden the mount, actual flags: %#x", lastFlags)
		}

		options := mountOptionsForTest(t, linkPath)
		assertMountOption(t, options, "ro", linkPath)
		assertMountOption(t, options, "nosuid", linkPath)
		assertMountOption(t, options, "nodev", linkPath)
	})

	t.Run("Classify a rejected remount as permanent", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_remount_rejected")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		makeMountPointForTest(t, sourceDir)

		originalSetattr := mountSetattrFn
		mountSetattrFn = func(int, string, uint, *unix.MountAttr) error { return unix.ENOSYS }
		t.Cleanup(func() { mountSetattrFn = originalSetattr })

		originalMount := remountMountFn
		calls := 0
		remountMountFn = func(string, string, string, uintptr, string) error {
			calls++
			return unix.EINVAL
		}
		t.Cleanup(func() { remountMountFn = originalMount })

		// EINVAL twice: retrying will not change the outcome; must be permanent instead of burning the retry budget.
		linkPath := filepath.Join(tempDir, "link_remount_rejected")
		err := CreateBindMount(sourceDir, linkPath)
		if !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Fatalf("Expected a permanent classification, actual: %v", err)
		}
		if calls != 2 {
			t.Errorf("Expected the base-flag retry before failing, actual remount calls: %d", calls)
		}

		isMount, mountErr := isMountPoint(linkPath)
		if mountErr != nil {
			t.Fatalf("Failed to check mount point: %v", mountErr)
		}
		if isMount {
			t.Error("Expected no residual mount after a failed remount")
		}
	})

	t.Run("Keep an infrastructure remount failure retryable", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_remount_transient")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		makeMountPointForTest(t, sourceDir)

		originalSetattr := mountSetattrFn
		mountSetattrFn = func(int, string, uint, *unix.MountAttr) error { return unix.ENOSYS }
		t.Cleanup(func() { mountSetattrFn = originalSetattr })

		originalMount := remountMountFn
		remountMountFn = func(string, string, string, uintptr, string) error {
			return unix.ENOMEM
		}
		t.Cleanup(func() { remountMountFn = originalMount })

		// ENOMEM is not terminal: no sentinel, left for the caller to retry.
		linkPath := filepath.Join(tempDir, "link_remount_transient")
		err := CreateBindMount(sourceDir, linkPath)
		if err == nil {
			t.Fatal("Expected the injected remount failure to be reported")
		}
		if errors.Is(err, ErrBindMountPermanentFailure) {
			t.Errorf("An infrastructure failure must stay retryable, actual: %v", err)
		}

		isMount, mountErr := isMountPoint(linkPath)
		if mountErr != nil {
			t.Fatalf("Failed to check mount point: %v", mountErr)
		}
		if isMount {
			t.Error("Expected no residual mount after a failed remount")
		}
	})

	t.Run("Classify a failed advisory-free retry by its own errno", func(t *testing.T) {
		// The first EINVAL only says the combination with advisory flags was rejected; the verdict follows the degraded retry's own failure:
		// missing permission must report exit 4, not the kernel-unsupported exit 5, and transient errors must stay retryable.
		// A nil sentinel means the retry failure must stay retryable, with no terminal sentinel.
		cases := []struct {
			name     string
			retryErr error
			sentinel error
		}{
			{name: "permission", retryErr: unix.EPERM, sentinel: ErrBindMountPermission},
			{name: "transient", retryErr: unix.ENOMEM},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sourceDir := filepath.Join(tempDir, "source_remount_retry_errno_"+tc.name)
				if err := os.Mkdir(sourceDir, 0755); err != nil {
					t.Fatalf("Failed to create source directory: %v", err)
				}
				makeMountPointForTest(t, sourceDir)

				originalSetattr := mountSetattrFn
				mountSetattrFn = func(int, string, uint, *unix.MountAttr) error { return unix.ENOSYS }
				t.Cleanup(func() { mountSetattrFn = originalSetattr })

				originalMount := remountMountFn
				calls := 0
				remountMountFn = func(string, string, string, uintptr, string) error {
					calls++
					if calls == 1 {
						return unix.EINVAL
					}
					return tc.retryErr
				}
				t.Cleanup(func() { remountMountFn = originalMount })

				linkPath := filepath.Join(tempDir, "link_remount_retry_errno_"+tc.name)
				err := CreateBindMount(sourceDir, linkPath)
				if err == nil {
					t.Fatal("Expected the injected retry failure to be reported")
				}
				if calls != 2 {
					t.Errorf("Expected exactly one advisory-free retry, actual remount calls: %d", calls)
				}
				if errors.Is(err, ErrBindMountUnsupported) {
					t.Errorf("The first EINVAL must not decide the verdict, actual: %v", err)
				}
				if tc.sentinel != nil {
					if !errors.Is(err, tc.sentinel) || !errors.Is(err, ErrBindMountPermanentFailure) {
						t.Errorf("Expected %v under the permanent umbrella, actual: %v", tc.sentinel, err)
					}
				} else if errors.Is(err, ErrBindMountPermanentFailure) {
					t.Errorf("A transient retry failure must stay retryable, actual: %v", err)
				}

				isMount, mountErr := isMountPoint(linkPath)
				if mountErr != nil {
					t.Fatalf("Failed to check mount point: %v", mountErr)
				}
				if isMount {
					t.Error("Expected no residual mount after a failed remount")
				}
			})
		}
	})
}

// TestVerifyPinnedMount covers the fd-based follow-up rule: steps after the mount must act on the fd, not the path.
func TestVerifyPinnedMount(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("Skipping bind mount test: root privilege (CAP_SYS_ADMIN) is required")
	}

	tempDir := t.TempDir()

	setupMountedLink := func(t *testing.T, suffix string) (string, int) {
		t.Helper()
		sourceDir := filepath.Join(tempDir, "source_"+suffix)
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		makeMountPointForTest(t, sourceDir)

		linkPath := filepath.Join(tempDir, "link_"+suffix)
		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Fatalf("Failed to create bind mount: %v", err)
		}
		mountedFD, err := unix.Open(linkPath, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("Failed to open the mounted link: %v", err)
		}
		t.Cleanup(func() { _ = unix.Close(mountedFD) })
		return linkPath, mountedFD
	}

	t.Run("Accept the mount the descriptor pins", func(t *testing.T) {
		linkPath, mountedFD := setupMountedLink(t, "pinned")
		defer unmountForTest(t, linkPath)

		if err := verifyPinnedMount(mountedFD, linkPath); err != nil {
			t.Fatalf("Expected the pinned mount to be accepted, actual: %v", err)
		}
	})

	t.Run("Treat an unresolvable path as agreement", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_renamed")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		makeMountPointForTest(t, sourceDir)

		// The mount point itself cannot be renamed (EBUSY), but its parent can,
		// with the same effect: the original path can no longer be opened.
		baseDir := filepath.Join(tempDir, "rename_base")
		if err := os.Mkdir(baseDir, 0755); err != nil {
			t.Fatalf("Failed to create link parent: %v", err)
		}
		linkPath := filepath.Join(baseDir, "link")
		if err := CreateBindMount(sourceDir, linkPath); err != nil {
			t.Fatalf("Failed to create bind mount: %v", err)
		}
		mountedFD, err := unix.Open(linkPath, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("Failed to open the mounted link: %v", err)
		}
		t.Cleanup(func() { _ = unix.Close(mountedFD) })

		movedBase := filepath.Join(tempDir, "rename_base_moved")
		if err := os.Rename(baseDir, movedBase); err != nil {
			t.Fatalf("Failed to rename the mounted link parent: %v", err)
		}
		defer unmountForTest(t, filepath.Join(movedBase, "link"))

		// An unreadable probe must not refuse rollback: the fd remains a safe unmount target.
		if err := verifyPinnedMount(mountedFD, linkPath); err != nil {
			t.Fatalf("Expected an unreadable path to count as agreement, actual: %v", err)
		}
	})

	t.Run("Reject a mount stacked on top of the pinned one", func(t *testing.T) {
		linkPath, mountedFD := setupMountedLink(t, "stacked")
		// Simulate another process stacking a layer on top of this request's mount.
		if err := syscall.Mount("tmpfs", linkPath, "tmpfs", 0, ""); err != nil {
			t.Skipf("Skipping: CAP_SYS_ADMIN is required: %v", err)
		}
		defer func() {
			unmountForTest(t, linkPath) // remove the stacked layer
			unmountForTest(t, linkPath) // remove this request's mount
		}()

		err := verifyPinnedMount(mountedFD, linkPath)
		if err == nil {
			t.Fatal("Expected a stacked mount to be rejected")
		}
		if !strings.Contains(err.Error(), "instead of") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
	})
}

// TestCreateBindMount_ForeignOvermountIsNotDetached pins the two defect paths
// when the identity comparison is missing: a foreign mount stacked between
// mount(2) and Open must neither be hardened (modifying someone else's
// attributes) nor rolled back on failure (deleting someone else's mount).
// A failed comparison must keep all mounts and report a permanent failure.
// This test was red under the old implementation: rollback would unmount the
// foreign mount.
func TestCreateBindMount_ForeignOvermountIsNotDetached(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("Skipping bind mount test: root privilege (CAP_SYS_ADMIN) is required")
	}
	tempDir := t.TempDir()

	target := filepath.Join(tempDir, "target")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatalf("Failed to create target directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(target, "ours.txt"), []byte("ours"), 0o644); err != nil {
		t.Fatalf("Failed to write target file: %v", err)
	}
	makeMountPointForTest(t, target)

	// Different sources and contents: the Fstat mismatch is the foreign mount itself, not fixture noise.
	foreign := filepath.Join(tempDir, "foreign")
	if err := os.Mkdir(foreign, 0755); err != nil {
		t.Fatalf("Failed to create foreign directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(foreign, "theirs.txt"), []byte("theirs"), 0o644); err != nil {
		t.Fatalf("Failed to write foreign file: %v", err)
	}
	makeMountPointForTest(t, foreign)

	link := filepath.Join(tempDir, "link")

	// Stack the foreign mount onto the link right after the production mount(2)
	// succeeds, reproducing the race window between mount(2) and Open(link).
	original := createMountFn
	createMountFn = func(source, mountPoint, fstype string, flags uintptr, data string) error {
		if err := original(source, mountPoint, fstype, flags, data); err != nil {
			return err
		}
		return original(foreign, link, "", syscall.MS_BIND, "")
	}
	t.Cleanup(func() { createMountFn = original })

	err := CreateBindMount(target, link)

	if err == nil {
		t.Fatal("Expected an error but got none")
	}
	if !errors.Is(err, ErrBindMountPermanentFailure) {
		t.Fatalf("Expected a permanent failure verdict, actual: %v", err)
	}
	if !strings.Contains(err.Error(), "in place") {
		t.Errorf("Error must report the mount being kept in place, actual: %v", err)
	}

	// The foreign mount was not unmounted: still on top with its contents visible.
	content, readErr := os.ReadFile(filepath.Join(link, "theirs.txt"))
	if readErr != nil {
		t.Fatalf("Foreign mount must not have been detached: %v", readErr)
	}
	if string(content) != "theirs" {
		t.Errorf("Unexpected foreign content: %s", content)
	}

	// Clean up both layers: the foreign mount on top plus this request's mount.
	for {
		mounted, mountErr := isMountPoint(link)
		if mountErr != nil || !mounted {
			break
		}
		if unmountErr := syscall.Unmount(link, syscall.MNT_DETACH); unmountErr != nil {
			t.Logf("failed to unmount %s during cleanup: %v", link, unmountErr)
			break
		}
	}
}

// TestValidateExistingMountPoint covers the guard before the idempotency hit:
// hardening may act on the link only when it is a mount of its own; otherwise the remount and hardening would modify the larger mount carrying it.
func TestValidateExistingMountPoint(t *testing.T) {
	tempDir := t.TempDir()

	openMountPointFD := func(t *testing.T, path string) int {
		t.Helper()
		fd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("Failed to open %s: %v", path, err)
		}
		t.Cleanup(func() { _ = unix.Close(fd) })
		return fd
	}

	t.Run("Reject a directory that is not a mount point", func(t *testing.T) {
		plainDir := filepath.Join(tempDir, "plain_dir")
		if err := os.Mkdir(plainDir, 0755); err != nil {
			t.Fatalf("Failed to create directory: %v", err)
		}

		err := validateExistingMountPoint(plainDir, openMountPointFD(t, plainDir))
		if err == nil {
			t.Fatal("Expected a directory sharing its parent's mount to be refused")
		}
		if !strings.Contains(err.Error(), "is not a mount point") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
		// No sentinel: the mount is really gone; a retry should re-decide and take the creation path.
		if errors.Is(err, ErrBindMountPermanentFailure) {
			t.Errorf("A vanished mount must stay retryable, actual: %v", err)
		}
	})

	t.Run("Accept a directory that carries its own mount", func(t *testing.T) {
		mountedDir := filepath.Join(tempDir, "mounted_dir")
		if err := os.Mkdir(mountedDir, 0755); err != nil {
			t.Fatalf("Failed to create directory: %v", err)
		}
		makeMountPointForTest(t, mountedDir)

		if err := validateExistingMountPoint(mountedDir, openMountPointFD(t, mountedDir)); err != nil {
			t.Fatalf("Expected a real mount point to pass, actual: %v", err)
		}
	})
}

// TestRemountErrnoSentinel pins the remount-failure classification: it must
// separate permission problems (exit 4) from kernel-unsupported (exit 5) while keeping both permanent. Hardening and restore-inherited-attributes share this table.
func TestRemountErrnoSentinel(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want error
	}{
		{name: "EINVAL is a rejected flag set", err: unix.EINVAL, want: ErrBindMountUnsupported},
		{name: "ENOSYS lacks the syscall", err: unix.ENOSYS, want: ErrBindMountUnsupported},
		{name: "EOPNOTSUPP lacks the operation", err: unix.EOPNOTSUPP, want: ErrBindMountUnsupported},
		{name: "EPERM lacks the capability", err: unix.EPERM, want: ErrBindMountPermission},
		{name: "EACCES lacks the capability", err: unix.EACCES, want: ErrBindMountPermission},
		{name: "EROFS is a read-only namespace", err: unix.EROFS, want: ErrBindMountPermission},
		// %w wrapping still classifies: the errno already carries diagnostic text from upper layers before reaching the decision point.
		{name: "wrapped EPERM still classifies", err: fmt.Errorf("remount failed: %w", unix.EPERM), want: ErrBindMountPermission},
		{name: "ENOMEM stays retryable", err: unix.ENOMEM, want: nil},
		{name: "EBUSY stays retryable", err: unix.EBUSY, want: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := remountErrnoSentinel(tt.err)
			if tt.want == nil {
				if got != nil {
					t.Fatalf("Expected %v to stay retryable, actual: %v", tt.err, got)
				}
				return
			}
			if !errors.Is(got, tt.want) {
				t.Fatalf("Expected %v to classify as %v, actual: %v", tt.err, tt.want, got)
			}
			// The specific sentinel only classifies here, without its own umbrella
			// wrap: the "still permanent after classification" invariant is guaranteed
			// by the production sites wrapping ErrBindMountPermanentFailure together
			// (specific first), and the site behavior is pinned by TestCreateBindMount's
			// injection cases. Asserting the umbrella on the bare return value would
			// demand the classifier wrap for the site, and the site's extra wrap would
			// duplicate the umbrella in the error text.
		})
	}
}

// TestMountTreeStateFromEntries verifies the whole-subtree hardening verdict and the parent-ID graph walk.
func TestMountTreeStateFromEntries(t *testing.T) {
	hardenedTree := strings.Join([]string{
		"100 1 0:50 / /run/csi/mount-root/nas/abc rw,nosuid,nodev shared:7 - tmpfs tmpfs rw",
		"101 100 0:51 / /run/csi/mount-root/nas/abc/sub rw,nosuid,nodev - tmpfs tmpfs rw",
		"200 1 0:52 / /elsewhere rw,nosuid,nodev - tmpfs tmpfs rw",
	}, "\n")

	t.Run("Report a fully hardened subtree", func(t *testing.T) {
		entries, err := mountInfoEntriesFromReader(strings.NewReader(hardenedTree))
		if err != nil {
			t.Fatalf("Failed to parse mountinfo: %v", err)
		}
		hasNested, hardened, err := mountTreeStateFromEntries(100, entries)
		if err != nil {
			t.Fatalf("Failed to inspect mount tree: %v", err)
		}
		if !hasNested {
			t.Error("Expected the subtree mount to be detected")
		}
		if !hardened {
			t.Error("Expected the whole subtree to be reported as hardened")
		}
	})

	t.Run("Report an unhardened nested mount", func(t *testing.T) {
		content := strings.Replace(hardenedTree, "/sub rw,nosuid,nodev", "/sub rw", 1)
		entries, err := mountInfoEntriesFromReader(strings.NewReader(content))
		if err != nil {
			t.Fatalf("Failed to parse mountinfo: %v", err)
		}
		// Looking only at the top would miss nested mounts still carrying suid/dev.
		if _, hardened, err := mountTreeStateFromEntries(100, entries); err != nil || hardened {
			t.Fatalf("Expected the subtree to be reported as not hardened, err: %v, hardened: %v", err, hardened)
		}
	})

	t.Run("Reject a mount ID absent from mountinfo", func(t *testing.T) {
		entries, err := mountInfoEntriesFromReader(strings.NewReader(hardenedTree))
		if err != nil {
			t.Fatalf("Failed to parse mountinfo: %v", err)
		}
		if _, _, err := mountTreeStateFromEntries(999, entries); err == nil {
			t.Fatal("Expected an error for a mount ID missing from mountinfo")
		}
	})
}

// TestBindMountSelfLinkAndMountEvidence pins the self-bind guard and the split
// between the inode-based idempotency check and the under-lock mount-evidence
// guard: identical paths must be refused as invalid, inode equality hits the
// idempotency branch, and a shared-inode directory that is not its own mount
// must be refused before any hardening.
func TestBindMountSelfLinkAndMountEvidence(t *testing.T) {
	source := t.TempDir()

	err := CreateBindMount(source, source)
	if !errors.Is(err, ErrBindMountInvalidPath) || !errors.Is(err, ErrBindMountPermanentFailure) {
		t.Fatalf("self-bind must be invalid path plus umbrella, actual: %v", err)
	}

	// dev+ino equality hits the idempotency branch; reading the mount table is
	// only a log confirmation and never changes the verdict.
	if mounted, err := isBindMounted(source, source); err != nil || !mounted {
		t.Fatalf("inode equality should hit idempotency: mounted=%v, err=%v", mounted, err)
	}

	// The under-lock guard must refuse a shared-inode directory that is not a
	// mount, so hardening never lands on the parent mount carrying it.
	if err := ensureExistingBindMountHardened(source, source); err == nil {
		t.Fatal("a shared-inode directory that is not a mount must be refused")
	}
}
