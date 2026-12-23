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

package mountpath

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	tempDir := t.TempDir()
	customBin := filepath.Join(tempDir, "tools", "bin")
	if err := os.MkdirAll(customBin, 0o755); err != nil {
		t.Fatalf("create custom PATH directory: %v", err)
	}
	parentLink := filepath.Join(tempDir, "usr-link")
	if err := os.Symlink("/usr", parentLink); err != nil {
		t.Fatalf("create parent symlink: %v", err)
	}
	relativeParentLink := filepath.Join(tempDir, "tools-link")
	if err := os.Symlink("tools", relativeParentLink); err != nil {
		t.Fatalf("create relative parent symlink: %v", err)
	}
	protectedChild := filepath.Join(customBin, "child")
	if err := os.MkdirAll(protectedChild, 0o755); err != nil {
		t.Fatalf("create protected child directory: %v", err)
	}
	parentTraversalLink := filepath.Join(tempDir, "parent-traversal-link")
	if err := os.Symlink(protectedChild, parentTraversalLink); err != nil {
		t.Fatalf("create parent traversal symlink: %v", err)
	}
	parentTraversalPath := parentTraversalLink + string(filepath.Separator) + ".." + string(filepath.Separator) + "payload"
	symlinkTargetParentLink := filepath.Join(tempDir, "symlink-target-parent-link")
	symlinkTargetWithParent := filepath.Base(parentTraversalLink) + string(filepath.Separator) + ".."
	if err := os.Symlink(symlinkTargetWithParent, symlinkTargetParentLink); err != nil {
		t.Fatalf("create symlink target parent traversal: %v", err)
	}
	rootLink := filepath.Join(tempDir, "root-link")
	if err := os.Symlink(string(filepath.Separator), rootLink); err != nil {
		t.Fatalf("create root symlink: %v", err)
	}
	fileParent := filepath.Join(tempDir, "file-parent")
	if err := os.WriteFile(fileParent, []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("create parent file: %v", err)
	}
	relativeFileParentLink := filepath.Join(tempDir, "relative-file-parent-link")
	relativeFileParentTarget := filepath.Base(fileParent) + string(filepath.Separator) + ".." + string(filepath.Separator) + "workspace"
	if err := os.Symlink(relativeFileParentTarget, relativeFileParentLink); err != nil {
		t.Fatalf("create relative file parent symlink: %v", err)
	}
	absoluteFileParentLink := filepath.Join(tempDir, "absolute-file-parent-link")
	absoluteFileParentTarget := fileParent + string(filepath.Separator) + ".." + string(filepath.Separator) + "workspace"
	if err := os.Symlink(absoluteFileParentTarget, absoluteFileParentLink); err != nil {
		t.Fatalf("create absolute file parent symlink: %v", err)
	}
	dotFileParentLink := filepath.Join(tempDir, "dot-file-parent-link")
	dotFileParentTarget := filepath.Base(fileParent) + string(filepath.Separator) + "." + string(filepath.Separator) + "workspace"
	if err := os.Symlink(dotFileParentTarget, dotFileParentLink); err != nil {
		t.Fatalf("create dot file parent symlink: %v", err)
	}

	tests := []struct {
		name      string
		path      string
		pathEnv   string
		wantError bool
	}{
		{name: "safe existing parent", path: filepath.Join(tempDir, "workspace", "data"), pathEnv: customBin},
		{name: "safe missing parents", path: filepath.Join(tempDir, "missing", "nested", "data"), pathEnv: customBin},
		{name: "PATH entry resolving to root does not reject safe path", path: filepath.Join(tempDir, "workspace", "data"), pathEnv: rootLink},
		{name: "parent path is a file", path: filepath.Join(fileParent, "data"), pathEnv: customBin, wantError: true},
		{name: "empty path", path: "", pathEnv: customBin, wantError: true},
		{name: "path containing NUL", path: filepath.Join(tempDir, "workspace") + "\x00data", pathEnv: customBin, wantError: true},
		{name: "path containing parent segment", path: parentTraversalPath, pathEnv: customBin, wantError: true},
		{name: "symlink target parent segment resolves into PATH directory", path: filepath.Join(symlinkTargetParentLink, "payload"), pathEnv: customBin, wantError: true},
		{name: "relative symlink target cannot traverse through file", path: filepath.Join(relativeFileParentLink, "payload"), pathEnv: customBin, wantError: true},
		{name: "absolute symlink target cannot traverse through file", path: filepath.Join(absoluteFileParentLink, "payload"), pathEnv: customBin, wantError: true},
		{name: "symlink target dot segment cannot traverse through file", path: filepath.Join(dotFileParentLink, "payload"), pathEnv: customBin, wantError: true},
		{name: "relative path", path: "workspace/data", pathEnv: customBin, wantError: true},
		{name: "filesystem root", path: "/", pathEnv: customBin, wantError: true},
		{name: "proc root", path: "/proc", pathEnv: customBin, wantError: true},
		{name: "proc child", path: "/proc/self/root", pathEnv: customBin, wantError: true},
		{name: "proc sibling prefix", path: "/proc-safe/data", pathEnv: customBin},
		{name: "standard executable directory", path: "/usr/local/sbin", pathEnv: customBin, wantError: true},
		{name: "below standard executable directory", path: "/usr/local/sbin/extensions", pathEnv: customBin, wantError: true},
		{name: "dot-dot-prefixed child of standard executable directory", path: "/usr/local/sbin/..hidden", pathEnv: customBin, wantError: true},
		{name: "ancestor that would shadow standard executable directory", path: "/usr/local", pathEnv: customBin, wantError: true},
		{name: "standard directory sibling prefix", path: "/usr/bin-safe", pathEnv: customBin},
		{name: "runtime attach root itself", path: "/root", pathEnv: customBin, wantError: true},
		{name: "/run itself", path: "/run", pathEnv: customBin, wantError: true},
		{name: "subdirectory below /run", path: "/run/agentcore/agent", pathEnv: customBin},
		{name: "subdirectory below /var/run agent", path: "/var/run/agentcore/agent", pathEnv: customBin},
		{name: "subdirectory below /var/run sandbox", path: "/var/run/agentcore/sandbox", pathEnv: customBin},
		{name: "/var/run itself", path: "/var/run", pathEnv: customBin, wantError: true},
		{name: "ancestor that would shadow /var/run", path: "/var", pathEnv: customBin, wantError: true},
		{name: "ancestor that would shadow /usr/bin", path: "/usr", pathEnv: customBin, wantError: true},
		{name: "CSI mount-root subdirectory stays refused", path: "/run/csi/mounts", pathEnv: customBin, wantError: true},
		{name: "CSI socket subdirectory stays refused", path: "/var/run/csi/sockets", pathEnv: customBin, wantError: true},
		{name: "subdirectory below /etc stays refused", path: "/etc/ssl", pathEnv: customBin, wantError: true},
		{name: "subdirectory below /etc stays refused (cron)", path: "/etc/cron.d", pathEnv: customBin, wantError: true},
		{name: "subdirectory below /sys stays refused", path: "/sys/fs/cgroup", pathEnv: customBin, wantError: true},
		{name: "subdirectory below /dev stays refused", path: "/dev/shm", pathEnv: customBin, wantError: true},
		{name: "subdirectory below /usr/lib stays refused", path: "/usr/lib/subdir", pathEnv: customBin, wantError: true},
		{name: "subdirectory below /boot stays refused", path: "/boot/grub", pathEnv: customBin, wantError: true},
		{name: "ancestor of /mnt/envd stays refused", path: "/mnt", pathEnv: customBin, wantError: true},
		{name: "/home itself stays refused", path: "/home", pathEnv: customBin, wantError: true},
		{name: "subdirectory below /home", path: "/home/user/data", pathEnv: customBin},
		{name: "user data below /home", path: "/home/teleagent/.data", pathEnv: customBin},
		{name: "custom PATH directory", path: customBin, pathEnv: customBin, wantError: true},
		{name: "below custom PATH directory", path: filepath.Join(customBin, "plugins"), pathEnv: customBin, wantError: true},
		{name: "ancestor of custom PATH directory", path: filepath.Dir(customBin), pathEnv: customBin, wantError: true},
		{name: "symlinked parent resolves into executable directory", path: filepath.Join(parentLink, "bin"), pathEnv: customBin, wantError: true},
		{name: "relative symlinked parent resolves into PATH directory", path: filepath.Join(relativeParentLink, "bin", "data"), pathEnv: customBin, wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(tt.path, tt.pathEnv)
			if tt.wantError {
				if !errors.Is(err, ErrUnsafeMountPath) {
					t.Fatalf("Validate(%q) error = %v, want ErrUnsafeMountPath", tt.path, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate(%q) unexpected error: %v", tt.path, err)
			}
		})
	}
}

func TestValidateToleratesSubdirectoryBelowRoot(t *testing.T) {
	// Resolving a path beneath /root needs search permission on /root, which
	// a non-root CI runner lacks (mode 0700). The /run and /var/run rows in
	// TestValidate exercise the same tolerance code path there.
	if !rootTraversable() {
		t.Skip("/root is not traversable for this user")
	}
	if err := Validate("/root/agentcore/agent", "/usr/bin"); err != nil {
		t.Fatalf("Validate(/root/agentcore/agent) unexpected error: %v", err)
	}
}

// rootTraversable reports whether this process can resolve paths beneath
// /root. A non-root user gets EACCES instead of NotExist there.
func rootTraversable() bool {
	_, err := os.Lstat("/root/.mountpath-probe")
	return !errors.Is(err, os.ErrPermission)
}

func TestResolveExistingPrefixRejectsSymlinkLoop(t *testing.T) {
	tempDir := t.TempDir()
	first := filepath.Join(tempDir, "first")
	second := filepath.Join(tempDir, "second")
	if err := os.Symlink("second", first); err != nil {
		t.Fatalf("create first symlink: %v", err)
	}
	if err := os.Symlink("first", second); err != nil {
		t.Fatalf("create second symlink: %v", err)
	}

	_, _, err := resolveExistingPrefix(first)
	if !errors.Is(err, ErrUnsafeMountPath) {
		t.Fatalf("resolveExistingPrefix(%q) error = %v, want ErrUnsafeMountPath", first, err)
	}
	if !strings.Contains(err.Error(), "too many symbolic links") {
		t.Fatalf("resolveExistingPrefix(%q) error = %v, want symbolic link limit reason", first, err)
	}
}

func TestValidateClassifiesProtectedDirectoryResolutionFailures(t *testing.T) {
	tempDir := t.TempDir()
	first := filepath.Join(tempDir, "first")
	second := filepath.Join(tempDir, "second")
	if err := os.Symlink("second", first); err != nil {
		t.Fatalf("create first symlink: %v", err)
	}
	if err := os.Symlink("first", second); err != nil {
		t.Fatalf("create second symlink: %v", err)
	}
	regularFile := filepath.Join(tempDir, "regular-file")
	if err := os.WriteFile(regularFile, []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("create regular file: %v", err)
	}
	customBin := filepath.Join(tempDir, "custom-bin")
	if err := os.Mkdir(customBin, 0o755); err != nil {
		t.Fatalf("create custom PATH directory: %v", err)
	}

	t.Run("environment failure is unverifiable", func(t *testing.T) {
		tests := []struct {
			name       string
			pathEnv    string
			wantReason string
		}{
			{name: "symlink loop", pathEnv: first, wantReason: "too many symbolic links"},
			{name: "regular file traversal", pathEnv: filepath.Join(regularFile, "bin"), wantReason: "is not a directory"},
		}
		safeTarget := filepath.Join(tempDir, "safe", "mount")
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				err := Validate(safeTarget, tt.pathEnv)
				if !errors.Is(err, ErrMountPathUnverifiable) {
					t.Fatalf("Validate(%q, %q) error = %v, want ErrMountPathUnverifiable", safeTarget, tt.pathEnv, err)
				}
				if errors.Is(err, ErrUnsafeMountPath) {
					t.Fatalf("Validate(%q, %q) error = %v, must not be ErrUnsafeMountPath", safeTarget, tt.pathEnv, err)
				}
				if !strings.Contains(err.Error(), tt.wantReason) {
					t.Fatalf("Validate(%q, %q) error = %v, want reason %q", safeTarget, tt.pathEnv, err, tt.wantReason)
				}
			})
		}
	})

	t.Run("known policy violation takes precedence", func(t *testing.T) {
		tests := []struct {
			name    string
			path    string
			pathEnv string
		}{
			{name: "fixed protected directory", path: "/usr/local/sbin", pathEnv: first},
			{name: "valid PATH entry after loop", path: customBin, pathEnv: first + string(os.PathListSeparator) + customBin},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				err := Validate(tt.path, tt.pathEnv)
				if !errors.Is(err, ErrUnsafeMountPath) {
					t.Fatalf("Validate(%q, %q) error = %v, want ErrUnsafeMountPath", tt.path, tt.pathEnv, err)
				}
				if errors.Is(err, ErrMountPathUnverifiable) {
					t.Fatalf("Validate(%q, %q) error = %v, must not be ErrMountPathUnverifiable", tt.path, tt.pathEnv, err)
				}
			})
		}
	})
}

func TestValidateRelativeAndEmptyPATHEntries(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}

	separator := string(os.PathListSeparator)
	tests := []struct {
		name    string
		path    string
		pathEnv string
	}{
		{name: "empty PATH entry means working directory", path: filepath.Join(cwd, "mount"), pathEnv: separator},
		{name: "relative PATH entry resolves from working directory", path: filepath.Join(cwd, "tools"), pathEnv: "tools"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := Validate(tt.path, tt.pathEnv); !errors.Is(err, ErrUnsafeMountPath) {
				t.Fatalf("Validate(%q) error = %v, want ErrUnsafeMountPath", tt.path, err)
			}
		})
	}
}

func TestValidateEmptyPATHEntryDoesNotProtectFilesystemRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("filesystem root semantics are Unix-specific")
	}

	originalCWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(originalCWD); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})
	target := filepath.Join(t.TempDir(), "mount")
	if err := os.Chdir(string(filepath.Separator)); err != nil {
		t.Fatalf("change to filesystem root: %v", err)
	}

	if err := Validate(target, string(os.PathListSeparator)); err != nil {
		t.Fatalf("Validate(%q) with an empty PATH entry at filesystem root: %v", target, err)
	}
}

func TestValidateRejectsProcMagicLinkChain(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("procfs magic links are Linux-specific")
	}

	parentLink := filepath.Join(t.TempDir(), "container-root")
	if err := os.Symlink("/proc/self/root", parentLink); err != nil {
		t.Fatalf("create procfs symlink: %v", err)
	}
	if err := Validate(filepath.Join(parentLink, "var", "data"), "/usr/bin"); !errors.Is(err, ErrUnsafeMountPath) {
		t.Fatalf("Validate through /proc/self/root error = %v, want ErrUnsafeMountPath", err)
	}
}

func TestPathsOverlap(t *testing.T) {
	tests := []struct {
		name   string
		first  string
		second string
		want   bool
	}{
		{name: "identical", first: "/etc", second: "/etc", want: true},
		{name: "first contains second", first: "/etc", second: "/etc/passwd", want: true},
		{name: "second contains first", first: "/etc/passwd", second: "/etc", want: true},
		{name: "root contains every absolute path", first: "/", second: "/var/data", want: true},
		{name: "sibling prefix does not match", first: "/etc-backup", second: "/etc", want: false},
		{name: "siblings", first: "/var/a", second: "/var/b", want: false},
		{name: "unclean input is cleaned first", first: "/etc/../etc", second: "/etc/passwd", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := PathsOverlap(tt.first, tt.second); got != tt.want {
				t.Fatalf("PathsOverlap(%q, %q) = %v, want %v", tt.first, tt.second, got, tt.want)
			}
		})
	}
}

func TestProtectedPathConflict(t *testing.T) {
	protectedDirs := []string{"/root", "/var/run", "/home", "/srv/app", "/data/root"}
	tests := []struct {
		name          string
		path          string
		wantProtected string
	}{
		{name: "no conflict", path: "/opt/data"},
		{name: "runtime attach root itself", path: "/root", wantProtected: "/root"},
		{name: "subdirectory below tolerant directory", path: "/root/agentcore/agent"},
		{name: "subdirectory below /var/run", path: "/var/run/agentcore/sandbox"},
		{name: "ancestor that would shadow tolerant directory", path: "/var", wantProtected: "/var/run"},
		{name: "user data root itself", path: "/home", wantProtected: "/home"},
		{name: "subdirectory below /home", path: "/home/teleagent/.data"},
		{name: "subdirectory below strict protected directory", path: "/srv/app/conf", wantProtected: "/srv/app"},
		// The mode is derived from the entry's path text: a symlink alias of a
		// tolerant directory is treated with strict coverage (fail-closed).
		{name: "symlink alias of a tolerant directory stays strict", path: "/data/root/x", wantProtected: "/data/root"},
		{name: "unclean input is cleaned first", path: "/srv/app/../app", wantProtected: "/srv/app"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ProtectedPathConflict(tt.path, protectedDirs); got != tt.wantProtected {
				t.Fatalf("ProtectedPathConflict(%q) = %q, want %q", tt.path, got, tt.wantProtected)
			}
		})
	}
}

func TestResolveExistingPrefixSkipsDotSegments(t *testing.T) {
	tempDir := t.TempDir()
	realDir := filepath.Join(tempDir, "real")
	if err := os.MkdirAll(filepath.Join(realDir, "sub"), 0o755); err != nil {
		t.Fatalf("create real directory: %v", err)
	}
	// A symlink target may carry a dot segment or a doubled separator. The kernel
	// treats both as a no-op step, so the walk has to skip them as well.
	link := filepath.Join(tempDir, "link")
	if err := os.Symlink("./real//sub", link); err != nil {
		t.Fatalf("create dot-segment symlink: %v", err)
	}

	resolved, traversedProc, err := resolveExistingPrefix(link)
	if err != nil {
		t.Fatalf("resolveExistingPrefix(%q): %v", link, err)
	}
	if traversedProc {
		t.Fatalf("resolveExistingPrefix(%q) reported procfs traversal", link)
	}
	// The temp directory itself may sit behind a symlink, for example /var on
	// macOS, so compare against the fully resolved target.
	want, evalErr := filepath.EvalSymlinks(filepath.Join(realDir, "sub"))
	if evalErr != nil {
		t.Fatalf("resolve expected path: %v", evalErr)
	}
	if resolved != want {
		t.Fatalf("resolveExistingPrefix(%q) = %q, want %q", link, resolved, want)
	}
}

func TestProtectedDirectoriesSkipsSymlinkAliasOfAllowedPath(t *testing.T) {
	tempDir := t.TempDir()
	realDir := filepath.Join(tempDir, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatalf("create real directory: %v", err)
	}
	link := filepath.Join(tempDir, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	policy, err := NewPolicy(nil, []string{realDir})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	// The PATH entry is the alias, so the lexical entry is not itself allowed, but
	// the location it resolves to is. Neither may stay protected.
	protected, resolveErr := protectedDirectories(link, policy)
	if resolveErr != nil {
		t.Fatalf("protectedDirectories(%q): %v", link, resolveErr)
	}
	for _, dir := range protected {
		if dir.path == link || dir.path == realDir {
			t.Fatalf("protected list must not contain the allowed path %q: %v", dir.path, protected)
		}
	}
}

func TestProtectedDirectoriesReportsUnresolvableWorkingDirectory(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("getcwd on a removed directory only fails on Linux")
	}

	dir := t.TempDir()
	originalCWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(originalCWD); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("change directory: %v", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("remove working directory: %v", err)
	}

	// A relative PATH entry cannot be anchored once the working directory is gone,
	// so the failure has to be reported instead of silently dropped.
	if _, resolveErr := protectedDirectories("relative-path", nil); resolveErr == nil {
		t.Fatal("protectedDirectories must report an unresolvable working directory")
	}
}
