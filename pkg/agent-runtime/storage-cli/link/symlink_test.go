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

// TestCreateSymlink covers source validation, creation, and idempotency.
func TestCreateSymlink(t *testing.T) {
	// Create a temporary directory for testing
	tempDir := t.TempDir()
	t.Setenv("PATH", filepath.Join(tempDir, "bin"))

	t.Run("reject self-link without removing source", func(t *testing.T) {
		source := filepath.Join(tempDir, "self-link-source")
		if err := os.Mkdir(source, 0755); err != nil {
			t.Fatal(err)
		}
		if err := CreateSymlink(source, source); err == nil {
			t.Fatal("self-link was accepted")
		}
		if info, err := os.Lstat(source); err != nil || !info.IsDir() {
			t.Fatal("self-link rejection changed the source directory")
		}
	})

	t.Run("empty target is refused without touching the link", func(t *testing.T) {
		linkPath := filepath.Join(tempDir, "empty-target-link")
		err := CreateSymlink("", linkPath)
		if err == nil || !strings.Contains(err.Error(), "target path cannot be empty") {
			t.Fatalf("Expected the empty target to be refused, got: %v", err)
		}
		if _, lstatErr := os.Lstat(linkPath); !os.IsNotExist(lstatErr) {
			t.Fatalf("Expected the link to remain untouched, stat: %v", lstatErr)
		}
	})

	t.Run("policy-rejected link keeps the source untouched", func(t *testing.T) {
		source := filepath.Join(tempDir, "policy-source")
		if err := os.Mkdir(source, 0755); err != nil {
			t.Fatal(err)
		}
		// A relative link is refused by the entry policy before any mutation.
		err := CreateSymlink(source, "relative/link")
		if err == nil {
			t.Fatal("relative link was accepted")
		}
		if !errors.Is(err, mountpath.ErrUnsafeMountPath) {
			t.Fatalf("Expected ErrUnsafeMountPath, got: %v", err)
		}
	})

	t.Run("relative source resolves from working directory", func(t *testing.T) {
		source := filepath.Join(tempDir, "relative-source")
		if err := os.Mkdir(source, 0755); err != nil {
			t.Fatal(err)
		}
		cwd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		relative, err := filepath.Rel(cwd, source)
		if err != nil {
			t.Fatal(err)
		}
		destination := filepath.Join(tempDir, "different-parent", "link")
		if err := CreateSymlink(relative, destination); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(destination); err != nil || !info.IsDir() {
			t.Fatal("relative source produced a dangling symlink")
		}
	})

	t.Run("Successfully create directory symlink", func(t *testing.T) {
		// Prepare test directory
		sourceDir := filepath.Join(tempDir, "source_dir")
		err := os.Mkdir(sourceDir, 0755)
		if err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}

		linkPath := filepath.Join(tempDir, "link_dir")

		// Execute function
		err = CreateSymlink(sourceDir, linkPath)

		// Verify result
		if err != nil {
			t.Errorf("Failed to create symlink: %v", err)
			return
		}

		// Verify symlink was created successfully
		stat, err := os.Lstat(linkPath)
		if err != nil {
			t.Errorf("Cannot get symlink status: %v", err)
			return
		}

		if stat.Mode()&os.ModeSymlink == 0 {
			t.Error("Created item is not a symlink")
			return
		}

		// Verify symlink target
		target, err := os.Readlink(linkPath)
		if err != nil {
			t.Errorf("Cannot read symlink target: %v", err)
			return
		}

		if target != sourceDir {
			t.Errorf("Incorrect symlink target, expected: %s, actual: %s", sourceDir, target)
		}
	})

	t.Run("Return error when target doesn't exist", func(t *testing.T) {
		nonexistentDir := filepath.Join(tempDir, "nonexistent_dir")
		linkPath := filepath.Join(tempDir, "link_dir")

		err := CreateSymlink(nonexistentDir, linkPath)

		if err == nil {
			t.Error("Expected error but got none")
			return
		}

		expectedMsg := "target does not exist:"
		if err.Error()[:len(expectedMsg)] != expectedMsg {
			t.Errorf("Incorrect error message, expected to contain: %s, actual: %s", expectedMsg, err.Error())
		}
		// A not-ready target is a transient classification and may be retried.
		if !errors.Is(err, ErrSymlinkTargetNotReady) {
			t.Errorf("Expected target-not-ready classification, actual: %v", err)
		}
		if errors.Is(err, ErrSymlinkPermanent) {
			t.Errorf("Target-not-ready must not be classified as permanent: %v", err)
		}
	})

	t.Run("Return error when target is not a directory", func(t *testing.T) {
		// Create a regular file
		filePath := filepath.Join(tempDir, "test_file.txt")
		err := os.WriteFile(filePath, []byte("test content"), 0644)
		if err != nil {
			t.Fatalf("Failed to create test file: %v", err)
		}

		linkPath := filepath.Join(tempDir, "link_dir")

		err = CreateSymlink(filePath, linkPath)

		if err == nil {
			t.Error("Expected error but got none")
			return
		}

		expectedMsg := "target is not a directory:"
		if err.Error()[:len(expectedMsg)] != expectedMsg {
			t.Errorf("Incorrect error message, expected to contain: %s, actual: %s", expectedMsg, err.Error())
		}
		if !errors.Is(err, ErrSymlinkPermanent) {
			t.Errorf("Expected permanent classification, actual: %v", err)
		}
	})

	t.Run("Return success when symlink with same target already exists", func(t *testing.T) {
		// Prepare test directory with unique names (avoid special chars in path)
		suffix := strings.ReplaceAll(t.Name(), "/", "_")
		sourceDir := filepath.Join(tempDir, "source_dir_"+suffix)
		err := os.Mkdir(sourceDir, 0755)
		if err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}

		linkPath := filepath.Join(tempDir, "link_dir_"+suffix)
		// Create a symlink pointing to the same target
		err = os.Symlink(sourceDir, linkPath)
		if err != nil {
			t.Fatalf("Failed to create existing symlink: %v", err)
		}

		// Call the function, expecting success (idempotency)
		err = CreateSymlink(sourceDir, linkPath)

		if err != nil {
			t.Errorf("Expected success but got error: %v", err)
			return
		}
	})

	t.Run("Return permanent error when link path exists as a non-directory", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_dir_link_file")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}

		linkPath := filepath.Join(tempDir, "link_file")
		if err := os.WriteFile(linkPath, []byte("existing"), 0644); err != nil {
			t.Fatalf("Failed to create link file: %v", err)
		}

		err := CreateSymlink(sourceDir, linkPath)

		if !errors.Is(err, ErrSymlinkPermanent) {
			t.Fatalf("Expected permanent classification, actual: %v", err)
		}
		// Downstream callers match this wording as text; it must not drift on the source side.
		if !strings.Contains(err.Error(), "link path exists as a non-directory") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
	})

	t.Run("Return permanent error when link directory is not empty", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_dir_non_empty_link")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}

		linkPath := filepath.Join(tempDir, "link_non_empty")
		if err := os.Mkdir(linkPath, 0755); err != nil {
			t.Fatalf("Failed to create link directory: %v", err)
		}
		if err := os.WriteFile(filepath.Join(linkPath, "existing.txt"), []byte("keep"), 0644); err != nil {
			t.Fatalf("Failed to create existing file: %v", err)
		}

		err := CreateSymlink(sourceDir, linkPath)

		if !errors.Is(err, ErrSymlinkPermanent) {
			t.Fatalf("Expected permanent classification, actual: %v", err)
		}
		if !strings.Contains(err.Error(), "directory is not empty") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
		// The refusal must not touch the existing contents.
		if _, statErr := os.Stat(filepath.Join(linkPath, "existing.txt")); statErr != nil {
			t.Errorf("Existing content must be left untouched, err: %v", statErr)
		}
	})

	t.Run("Return permanent error when incorrect symlink cannot be removed", func(t *testing.T) {
		if os.Geteuid() == 0 {
			// root ignores directory write permission, so unlink cannot be made to fail.
			t.Skip("Skipping: root can remove entries in a read-only directory")
		}
		sourceDir := filepath.Join(tempDir, "source_dir_remove_failure")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}

		linkDir := filepath.Join(tempDir, "readonly_link_parent")
		if err := os.Mkdir(linkDir, 0755); err != nil {
			t.Fatalf("Failed to create link parent: %v", err)
		}
		linkPath := filepath.Join(linkDir, "link")
		if err := os.Symlink(filepath.Join(tempDir, "wrong_target"), linkPath); err != nil {
			t.Fatalf("Failed to create existing symlink: %v", err)
		}
		if err := os.Chmod(linkDir, 0555); err != nil {
			t.Fatalf("Failed to make link parent read-only: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(linkDir, 0755) })

		err := CreateSymlink(sourceDir, linkPath)

		if !errors.Is(err, ErrSymlinkPermanent) {
			t.Fatalf("Expected permanent classification, actual: %v", err)
		}
		if !strings.Contains(err.Error(), "failed to remove incorrect symlink") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
	})
}
