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
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// TestCreateSymlinkRemoveFailure covers the symlink remove-failure branch.
//
// Use a mount point instead of a read-only parent to trigger the failure:
// root bypasses directory write permission, so permission-based cases can
// only Skip in the sandbox, while "a mount point cannot be rmdir'd" holds
// for root too. Downstream callers match this wording as text, so the source
// side must assert it.
func TestCreateSymlinkRemoveFailure(t *testing.T) {
	tempDir := t.TempDir()

	t.Run("Return permanent error when the empty link directory cannot be removed", func(t *testing.T) {
		sourceDir := filepath.Join(tempDir, "source_dir_mountpoint_link")
		if err := os.Mkdir(sourceDir, 0755); err != nil {
			t.Fatalf("Failed to create source directory: %v", err)
		}

		// An empty directory satisfies CreateSymlink's "replaceable" precondition,
		// but it is also a mount point, so rmdir returns EBUSY.
		linkPath := filepath.Join(tempDir, "link_mountpoint")
		if err := os.Mkdir(linkPath, 0755); err != nil {
			t.Fatalf("Failed to create link directory: %v", err)
		}
		if err := syscall.Mount(linkPath, linkPath, "", syscall.MS_BIND, ""); err != nil {
			t.Skipf("Skipping: CAP_SYS_ADMIN is required: %v", err)
		}
		t.Cleanup(func() { unmountForTest(t, linkPath) })

		err := CreateSymlink(sourceDir, linkPath)

		if !errors.Is(err, ErrSymlinkPermanent) {
			t.Fatalf("Expected permanent classification, actual: %v", err)
		}
		if !strings.Contains(err.Error(), "failed to remove empty directory for symlink") {
			t.Errorf("Incorrect error message, actual: %s", err.Error())
		}
	})
}
