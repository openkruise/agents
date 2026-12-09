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
	"testing"

	"github.com/openkruise/agents/pkg/agent-runtime/mountpath"
)

// TestCreateBindMountPinnedParent covers three contracts after the bind mount
// point is opened through a pinned parent: harmless parent-path symlinks are
// followed as usual, the dangling-parent diagnosis stays verbatim, and a
// replaced parent directory is refused as an unsafe path.
func TestCreateBindMountPinnedParent(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("Skipping bind mount test: root privilege (CAP_SYS_ADMIN) is required")
	}

	newSource := func(t *testing.T, root string) string {
		t.Helper()
		source := filepath.Join(root, "source")
		if err := os.Mkdir(source, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}
		if err := os.WriteFile(filepath.Join(source, "data.txt"), []byte("hello"), 0644); err != nil {
			t.Fatalf("Failed to create source file: %v", err)
		}
		makeMountPointForTest(t, source)
		return source
	}

	t.Run("Follow a symlinked parent", func(t *testing.T) {
		root := t.TempDir()
		source := newSource(t, root)
		realParent := filepath.Join(root, "real")
		if err := os.Mkdir(realParent, 0755); err != nil {
			t.Fatalf("Failed to create real parent: %v", err)
		}
		mustSymlink(t, realParent, filepath.Join(root, "alias"))
		linkPath := filepath.Join(root, "alias", "new", "link")

		if err := CreateBindMount(source, linkPath); err != nil {
			t.Fatalf("Expected a symlinked parent to be followed, actual: %v", err)
		}
		mounted := filepath.Join(realParent, "new", "link")
		defer unmountForTest(t, mounted)
		if isMount, err := isMountPoint(mounted); err != nil || !isMount {
			t.Fatalf("Expected the mount under the resolved parent, isMount: %v, err: %v", isMount, err)
		}
		content, err := os.ReadFile(filepath.Join(linkPath, "data.txt"))
		if err != nil || string(content) != "hello" {
			t.Fatalf("Expected the source content through the link, content: %q, err: %v", content, err)
		}
	})

	t.Run("Keep the wording for a dangling parent", func(t *testing.T) {
		root := t.TempDir()
		source := newSource(t, root)
		dangling := filepath.Join(root, "dangling")
		mustSymlink(t, filepath.Join(root, "missing"), dangling)
		linkPath := filepath.Join(dangling, "link")

		mkdirAllErr := os.MkdirAll(linkPath, 0755)
		if mkdirAllErr == nil {
			t.Fatal("Expected os.MkdirAll to refuse a dangling parent")
		}
		want := fmt.Sprintf("%v: failed to create bind mount point %s: %v",
			ErrBindMountPermanentFailure, linkPath, mkdirAllErr)

		err := CreateBindMount(source, linkPath)
		if !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Fatalf("Expected the permanent classification, actual: %v", err)
		}
		if err.Error() != want {
			t.Errorf("Wording drifted\n  actual: %v\n  want:   %s", err, want)
		}
	})

	t.Run("Reject a parent swapped after the recheck", func(t *testing.T) {
		root := t.TempDir()
		source := newSource(t, root)
		protected := filepath.Join(root, "bin")
		parent := filepath.Join(root, "parent")
		for _, dir := range []string{protected, parent} {
			if err := os.Mkdir(dir, 0755); err != nil {
				t.Fatalf("Failed to create %s: %v", dir, err)
			}
		}
		t.Setenv("PATH", protected)
		swapParentBeforePin(t, parent, protected)

		err := CreateBindMount(source, filepath.Join(parent, "data"))
		if !errors.Is(err, mountpath.ErrUnsafeMountPath) {
			t.Fatalf("Expected the pinned parent to be rejected, actual: %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(protected, "data")); !os.IsNotExist(statErr) {
			t.Errorf("Expected nothing created inside the protected directory, stat err: %v", statErr)
		}
	})
}
