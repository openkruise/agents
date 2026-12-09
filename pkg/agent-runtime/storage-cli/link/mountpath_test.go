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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openkruise/agents/pkg/agent-runtime/mountpath"
)

func TestValidateUserMountPath(t *testing.T) {
	tempDir := t.TempDir()
	// Use an isolated PATH rather than the developer's executable-search environment.
	t.Setenv("PATH", filepath.Join(tempDir, "bin"))

	tests := []struct {
		name string
		path string
	}{
		{name: "empty path", path: ""},
		{name: "relative path", path: "workspace/data"},
		{name: "filesystem root", path: "/"},
		{name: "path containing NUL", path: filepath.Join(tempDir, "workspace") + "\x00data"},
		// Preserve raw '..' segments; filepath.Join would remove them.
		{name: "raw dot-dot segment", path: tempDir + "/a/../../b"},
		{name: "protected system directory", path: "/etc"},
		{name: "below protected system directory", path: "/etc/sandbox"},
		{name: "runtime protected directory", path: "/opt/data"},
		{name: "runtime protected agent token dir", path: "/var/opt/sandbox/agent-token/token"},
		{name: "PATH directory itself", path: filepath.Join(tempDir, "bin")},
		{name: "below PATH directory", path: filepath.Join(tempDir, "bin", "tool")},
		{name: "ancestor of PATH directory", path: tempDir},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateUserMountPath(tt.path); !errors.Is(err, mountpath.ErrUnsafeMountPath) {
				t.Fatalf("ValidateUserMountPath(%q) error = %v, want ErrUnsafeMountPath", tt.path, err)
			}
		})
	}

	t.Run("safe missing path passes", func(t *testing.T) {
		// Missing parents are allowed; validation must not create them.
		if err := ValidateUserMountPath(filepath.Join(tempDir, "workspace", "data")); err != nil {
			t.Fatalf("ValidateUserMountPath() unexpected error: %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(tempDir, "workspace")); !os.IsNotExist(statErr) {
			t.Errorf("Precheck must not create directories, stat err: %v", statErr)
		}
	})
}

func TestValidateUserMountPathParentSymlink(t *testing.T) {
	tempDir := t.TempDir()
	protected := filepath.Join(tempDir, "bin")
	if err := os.Mkdir(protected, 0755); err != nil {
		t.Fatalf("Failed to create protected directory: %v", err)
	}
	t.Setenv("PATH", protected)
	parentLink := filepath.Join(tempDir, "parent-link")
	linkPath := filepath.Join(parentLink, "data")
	if err := os.Symlink(protected, parentLink); err != nil {
		t.Fatalf("Failed to create parent symlink: %v", err)
	}

	if err := ValidateUserMountPath(linkPath); !errors.Is(err, mountpath.ErrUnsafeMountPath) {
		t.Fatalf("Expected parent symlink into protected directory to be rejected, got: %v", err)
	}
}

// TestCreateSymlinkRechecksPathPolicyUnderLock ensures creation checks current
// PATH policy even when a prior independent precheck succeeded.
func TestCreateSymlinkRechecksPathPolicyUnderLock(t *testing.T) {
	tempDir := t.TempDir()
	target := filepath.Join(tempDir, "target")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatalf("Failed to create target: %v", err)
	}
	linkPath := filepath.Join(tempDir, "workspace", "link")

	// The destination does not overlap the initial PATH.
	t.Setenv("PATH", filepath.Join(tempDir, "bin"))
	if err := ValidateUserMountPath(linkPath); err != nil {
		t.Fatalf("Expected precheck to pass: %v", err)
	}

	// Creation must reject a destination that is now part of PATH.
	t.Setenv("PATH", filepath.Join(tempDir, "workspace"))
	if err := CreateSymlink(target, linkPath); !errors.Is(err, mountpath.ErrUnsafeMountPath) {
		t.Fatalf("Expected recheck to reject after PATH change, got: %v", err)
	}
	if _, statErr := os.Lstat(linkPath); !os.IsNotExist(statErr) {
		t.Errorf("Expected no symlink created after policy rejection, stat err: %v", statErr)
	}
}

// TestCreateSymlinkRechecksParentSymlinkUnderLock verifies that creation rejects
// a parent symlink into a protected directory after a prior precheck.
func TestCreateSymlinkRechecksParentSymlinkUnderLock(t *testing.T) {
	tempDir := t.TempDir()
	target := filepath.Join(tempDir, "target")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatalf("Failed to create target: %v", err)
	}
	protected := filepath.Join(tempDir, "bin")
	if err := os.Mkdir(protected, 0755); err != nil {
		t.Fatalf("Failed to create protected directory: %v", err)
	}
	t.Setenv("PATH", protected)
	parentLink := filepath.Join(tempDir, "parent-link")
	linkPath := filepath.Join(parentLink, "data")

	// The missing parent does not initially overlap a protected directory.
	if err := ValidateUserMountPath(linkPath); err != nil {
		t.Fatalf("Expected precheck to pass: %v", err)
	}

	// Replace the missing parent with a symlink into a protected directory.
	if err := os.Symlink(protected, parentLink); err != nil {
		t.Fatalf("Failed to create parent symlink: %v", err)
	}
	if err := CreateSymlink(target, linkPath); !errors.Is(err, mountpath.ErrUnsafeMountPath) {
		t.Fatalf("Expected recheck to reject after parent symlink change, got: %v", err)
	}
}

// TestCreateSymlinkRejectsUnsafeLinkBeforeSideEffects ensures policy rejection
// creates no destination entries or parent directories.
func TestCreateSymlinkRejectsUnsafeLinkBeforeSideEffects(t *testing.T) {
	tempDir := t.TempDir()
	target := filepath.Join(tempDir, "target")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatalf("Failed to create target: %v", err)
	}
	t.Setenv("PATH", filepath.Join(tempDir, "bin"))

	unsafePaths := []string{
		"",
		"relative/link",
		"/",
		tempDir + "/a/../../b",
		"/etc",
	}
	for _, unsafeLink := range unsafePaths {
		if err := CreateSymlink(target, unsafeLink); !errors.Is(err, mountpath.ErrUnsafeMountPath) {
			t.Fatalf("CreateSymlink(%q) error = %v, want ErrUnsafeMountPath", unsafeLink, err)
		}
	}

	// Only the pre-existing source may remain after all rejected requests.
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		t.Fatalf("Failed to read temp dir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if strings.Join(names, ",") != "target" {
		t.Fatalf("Expected no filesystem side effects from rejected requests, entries: %v", names)
	}
}
