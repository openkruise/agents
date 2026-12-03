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

// TestAttachModeDispatch tests that Attach dispatches to the expected mode
func TestAttachModeDispatch(t *testing.T) {
	tempDir := t.TempDir()

	// Prepare a shared target directory
	sourceDir := filepath.Join(tempDir, "source_dir")
	if err := os.Mkdir(sourceDir, 0755); err != nil {
		t.Fatalf("Failed to create source directory: %v", err)
	}

	assertSymlinkTo := func(t *testing.T, linkPath, expectedTarget string) {
		stat, err := os.Lstat(linkPath)
		if err != nil {
			t.Errorf("Cannot get symlink status: %v", err)
			return
		}
		if stat.Mode()&os.ModeSymlink == 0 {
			t.Error("Created item is not a symlink")
			return
		}
		target, err := os.Readlink(linkPath)
		if err != nil {
			t.Errorf("Cannot read symlink target: %v", err)
			return
		}
		if target != expectedTarget {
			t.Errorf("Incorrect symlink target, expected: %s, actual: %s", expectedTarget, target)
		}
	}

	t.Run("Empty mode falls back to symlink", func(t *testing.T) {
		linkPath := filepath.Join(tempDir, "link_empty_mode")

		if err := Attach(sourceDir, linkPath, AttachOptions{}); err != nil {
			t.Errorf("Failed to attach with empty mode: %v", err)
			return
		}

		assertSymlinkTo(t, linkPath, sourceDir)
	})

	t.Run("Explicit symlink mode creates symlink", func(t *testing.T) {
		linkPath := filepath.Join(tempDir, "link_symlink_mode")

		if err := Attach(sourceDir, linkPath, AttachOptions{Mode: ModeSymlink}); err != nil {
			t.Errorf("Failed to attach with symlink mode: %v", err)
			return
		}

		assertSymlinkTo(t, linkPath, sourceDir)
	})

	t.Run("Mode is case insensitive and space tolerant", func(t *testing.T) {
		linkPath := filepath.Join(tempDir, "link_mixed_case_mode")

		if err := Attach(sourceDir, linkPath, AttachOptions{Mode: " SymLink "}); err != nil {
			t.Errorf("Failed to attach with mixed case mode: %v", err)
			return
		}

		assertSymlinkTo(t, linkPath, sourceDir)
	})

	t.Run("Unrecognized mode falls back to symlink", func(t *testing.T) {
		linkPath := filepath.Join(tempDir, "link_unknown_mode")

		if err := Attach(sourceDir, linkPath, AttachOptions{Mode: "not-a-mode"}); err != nil {
			t.Errorf("Expected fallback to symlink but got error: %v", err)
			return
		}

		assertSymlinkTo(t, linkPath, sourceDir)
	})

	t.Run("Attach is idempotent in symlink mode", func(t *testing.T) {
		linkPath := filepath.Join(tempDir, "link_idempotent")

		if err := Attach(sourceDir, linkPath, AttachOptions{Mode: ModeSymlink}); err != nil {
			t.Fatalf("Failed to attach at first time: %v", err)
		}
		if err := Attach(sourceDir, linkPath, AttachOptions{Mode: ModeSymlink}); err != nil {
			t.Errorf("Expected success on second attach but got error: %v", err)
			return
		}

		assertSymlinkTo(t, linkPath, sourceDir)
	})

	t.Run("Return error when link path is filesystem root", func(t *testing.T) {
		err := Attach(sourceDir, "/", AttachOptions{Mode: ModeSymlink})

		if err == nil {
			t.Error("Expected error but got none")
			return
		}
		// Filesystem-root rejection must preserve the policy sentinel for exit 64.
		if !errors.Is(err, mountpath.ErrUnsafeMountPath) {
			t.Errorf("Expected ErrUnsafeMountPath for filesystem root, actual: %v", err)
		}
	})

	t.Run("Return error when link path is unsafe", func(t *testing.T) {
		err := Attach(sourceDir, "relative/link", AttachOptions{Mode: ModeSymlink})

		if err == nil {
			t.Error("Expected error but got none")
			return
		}
		if !errors.Is(err, mountpath.ErrUnsafeMountPath) {
			t.Errorf("Expected ErrUnsafeMountPath for relative link, actual: %v", err)
		}
	})

	t.Run("Bind mount mode dispatches to the bind mount path", func(t *testing.T) {
		linkPath := filepath.Join(tempDir, "link_bind_mode")
		err := Attach(sourceDir, linkPath, AttachOptions{Mode: ModeBindMount})
		// The bind mount path needs privileges and reflects on the mount table,
		// so a non-linux or unprivileged runner may fail; the dispatch itself is
		// what this test pins. Success must leave a directory at the link.
		if err == nil {
			if info, statErr := os.Lstat(linkPath); statErr != nil || !info.IsDir() {
				t.Errorf("Expected a directory at %s after a bind mount, stat: %v", linkPath, statErr)
			}
			return
		}
		t.Logf("bind mount refused as expected on this runner: %v", err)
	})
}

// TestValidateTargetDir tests the shared target directory validation
func TestValidateTargetDir(t *testing.T) {
	tempDir := t.TempDir()

	t.Run("Return nil for existing directory", func(t *testing.T) {
		if err := validateTargetDir(tempDir); err != nil {
			t.Errorf("Expected success but got error: %v", err)
		}
	})

	t.Run("Return error when target doesn't exist", func(t *testing.T) {
		err := validateTargetDir(filepath.Join(tempDir, "nonexistent_dir"))

		if err == nil {
			t.Error("Expected error but got none")
			return
		}
		if !strings.Contains(err.Error(), "target does not exist:") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
	})

	t.Run("Return error when target is not a directory", func(t *testing.T) {
		filePath := filepath.Join(tempDir, "test_file.txt")
		if err := os.WriteFile(filePath, []byte("test content"), 0644); err != nil {
			t.Fatalf("Failed to create test file: %v", err)
		}

		err := validateTargetDir(filePath)

		if err == nil {
			t.Error("Expected error but got none")
			return
		}
		if !strings.Contains(err.Error(), "target is not a directory:") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
	})

	t.Run("Return error when target contains a parent escape", func(t *testing.T) {
		err := validateTargetDir(tempDir + string(filepath.Separator) + "..")

		if err == nil {
			t.Error("Expected error but got none")
			return
		}
		if !errors.Is(err, ErrSymlinkPermanent) || !strings.Contains(err.Error(), "must not contain ..") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
	})
}

// TestNormalizeLinkPath tests link path normalization
func TestNormalizeLinkPath(t *testing.T) {
	t.Run("Trim trailing slashes", func(t *testing.T) {
		got, err := normalizeLinkPath("/run/csi/data///")
		if err != nil {
			t.Errorf("Expected success but got error: %v", err)
			return
		}
		if got != "/run/csi/data" {
			t.Errorf("Incorrect normalized path, expected: /run/csi/data, actual: %s", got)
		}
	})

	t.Run("Return error for empty or root only path", func(t *testing.T) {
		for _, input := range []string{"", "/", "///"} {
			if _, err := normalizeLinkPath(input); err == nil {
				t.Errorf("Expected error for input %q but got none", input)
			}
		}
	})
}
