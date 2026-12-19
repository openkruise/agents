//go:build !linux && !darwin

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
	"fmt"
	"os"
	"path/filepath"
)

// createSymlinkEntry is the string-path implementation for platforms other
// than Linux and Darwin, kept only for compilation and legacy behavior; the
// real runtime uses the pinned-parent implementation in symlink_unix.go.
func createSymlinkEntry(target, link string) error {
	// Ensure parent directory of link exists
	linkDir := filepath.Dir(link)
	if err := os.MkdirAll(linkDir, 0755); err != nil {
		return fmt.Errorf("failed to create parent directory %s: %v: %w", linkDir, err, ErrSymlinkPermanent)
	}

	// Handle the link path
	linkStat, err := os.Lstat(link)
	if err == nil {
		// Link path exists
		if linkStat.Mode()&os.ModeSymlink != 0 {
			// It's already a symlink
			existingTarget, readErr := os.Readlink(link)
			if readErr != nil {
				return fmt.Errorf("failed to read existing symlink: %v: %w", readErr, ErrSymlinkPermanent)
			}
			if existingTarget == target {
				return nil // Already correct symlink
			}
			// Wrong target → remove and recreate
			if err := os.Remove(link); err != nil {
				return fmt.Errorf("failed to remove incorrect symlink: %v: %w", err, ErrSymlinkPermanent)
			}
		} else {
			// It's not a symlink — check if it's an empty directory
			if !linkStat.IsDir() {
				return fmt.Errorf("link path exists as a non-directory: %s: %w", link, ErrSymlinkPermanent)
			}

			// Try to read dir — must be empty to safely replace
			dirEntries, err := os.ReadDir(link)
			if err != nil {
				return fmt.Errorf("failed to read directory entries: %v: %w", err, ErrSymlinkPermanent)
			}
			if len(dirEntries) > 0 {
				return fmt.Errorf("cannot create symlink: directory is not empty: %s: %w", link, ErrSymlinkPermanent)
			}

			// Safe to remove empty dir and replace with symlink
			if err := os.Remove(link); err != nil {
				return fmt.Errorf("failed to remove empty directory for symlink: %v: %w", err, ErrSymlinkPermanent)
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("failed to stat link path: %v: %w", err, ErrSymlinkPermanent)
	}

	// Now create the symlink
	// Creation failures are not permanent: ENOSPC/EEXIST races may succeed on retry.
	if err := os.Symlink(target, link); err != nil {
		return fmt.Errorf("failed to create symlink: %v", err)
	}

	return nil
}
