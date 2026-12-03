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
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// createSymlinkEntry performs the "remove or replace, then create" sequence
// under a pinned parent directory.
//
// After the under-lock recheck, workload processes may still replace one of
// link's parent directories; string-path operations would follow the replaced
// path and land the symlink elsewhere. Here the parent is first pinned with
// the original semantics (following symlinks in the parent path), the
// validation is rerun against the kernel-reported real location, and the
// directory creation, removal, and creation all happen relative to that
// directory. When the path was untouched, every step's result and error
// wording match the string-path implementation.
//
// Pinning only guarantees the landing spot is not redirected, not that the
// user still sees the result through the original path: before deciding on
// the entry and at both success exits, confirmSymlinkPublication checks once,
// and a changed path returns a retryable error instead of success.
func createSymlinkEntry(target, link string) error {
	if beforePinFn != nil {
		beforePinFn()
	}
	linkDir := filepath.Dir(link)
	name := filepath.Base(link)

	pinned, err := walkExistingDir(linkDir)
	if err != nil {
		return fmt.Errorf("failed to create parent directory %s: %v: %w", linkDir, err, ErrSymlinkPermanent)
	}
	validatedParent, err := validatedPinnedParent(pinned, name)
	if err != nil {
		_ = unix.Close(pinned.fd)
		return err
	}
	parentFD, err := createMissingDirs(pinned)
	if err != nil {
		return fmt.Errorf("failed to create parent directory %s: %v: %w", linkDir, err, ErrSymlinkPermanent)
	}
	defer func() { _ = unix.Close(parentFD) }()

	// Confirm before deciding on and removing the entry: when the requested
	// path no longer points at the pinned directory, do not treat it as a
	// normal request.
	if err := confirmSymlinkPublicationFn(parentFD, validatedParent, link); err != nil {
		return err
	}

	// Handle the link path
	var stat unix.Stat_t
	if len(link) >= pathMax {
		// The original Lstat fails here on an over-long path without touching
		// the filesystem.
		err = unix.ENAMETOOLONG
	} else {
		err = unix.Fstatat(parentFD, name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	}
	if err == nil {
		// Link path exists
		if stat.Mode&unix.S_IFMT == unix.S_IFLNK {
			// It's already a symlink
			existingTarget, readErr := readLinkAt(parentFD, name)
			if readErr != nil {
				return fmt.Errorf("failed to read existing symlink: %v: %w",
					&os.PathError{Op: "readlink", Path: link, Err: readErr}, ErrSymlinkPermanent)
			}
			if existingTarget == target {
				return confirmSymlinkPublicationFn(parentFD, validatedParent, link) // Already correct symlink
			}
			// Wrong target → remove and recreate
			if err := unix.Unlinkat(parentFD, name, 0); err != nil {
				return fmt.Errorf("failed to remove incorrect symlink: %v: %w",
					&os.PathError{Op: "remove", Path: link, Err: err}, ErrSymlinkPermanent)
			}
		} else {
			// It's not a symlink — check if it's an empty directory
			if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
				return fmt.Errorf("link path exists as a non-directory: %s: %w", link, ErrSymlinkPermanent)
			}

			// Try to read dir — must be empty to safely replace
			entries, err := countDirEntriesAt(parentFD, name, link)
			if err != nil {
				return fmt.Errorf("failed to read directory entries: %v: %w", err, ErrSymlinkPermanent)
			}
			if entries > 0 {
				return fmt.Errorf("cannot create symlink: directory is not empty: %s: %w", link, ErrSymlinkPermanent)
			}

			// Safe to remove empty dir and replace with symlink
			if err := unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR); err != nil {
				return fmt.Errorf("failed to remove empty directory for symlink: %v: %w",
					&os.PathError{Op: "remove", Path: link, Err: err}, ErrSymlinkPermanent)
			}
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("failed to stat link path: %v: %w",
			&os.PathError{Op: "lstat", Path: link, Err: err}, ErrSymlinkPermanent)
	}

	// Now create the symlink
	// Creation failures are not permanent: ENOSPC/EEXIST races may succeed on retry.
	if err := unix.Symlinkat(target, parentFD, name); err != nil {
		return fmt.Errorf("failed to create symlink: %v", &os.LinkError{Op: "symlink", Old: target, New: link, Err: err})
	}

	return confirmSymlinkPublicationFn(parentFD, validatedParent, link)
}

// confirmSymlinkPublicationFn is the test entry for the publication
// confirmation; production always calls the real implementation. Tests use
// it to replace the parent path around a confirmation, deterministically
// reproducing the race between confirmation and return.
var confirmSymlinkPublicationFn = confirmSymlinkPublication

// confirmSymlinkPublication confirms that what the user sees through the
// requested path is the pinned directory: the pinned directory is still at
// its validation-time location, and the requested parent path still resolves
// to it. Comparing rendered paths alone is not enough: when a symlink in the
// parent path is retargeted elsewhere, the pinned directory itself has not
// moved.
//
// Read-only: it deletes nothing, rolls nothing back, and never republishes
// along the changed string path. Failures carry no permanent-failure or
// unsafe-path sentinel and stay retryable; the next request re-pins.
// Legitimate parent-path symlinks are followed as usual. It does not close
// the caller-owned parentFD.
func confirmSymlinkPublication(parentFD int, validatedParent, link string) (retErr error) {
	if validatedParent == "" {
		// The real location was already unavailable at validation time: keep
		// the original degradation and add no path access.
		return nil
	}
	rendered, err := renderedPath(parentFD)
	if err != nil {
		// Do not turn this extra rendering failure into an environmental hard
		// refusal the original implementation never had.
		log.Printf("Warning: cannot resolve the pinned parent of %s, keeping the string-path verdict: %v", sanitizeLogValue(link), err)
		return nil
	}
	if rendered != validatedParent {
		return fmt.Errorf("symlink parent moved while publishing: %s -> %s", validatedParent, rendered)
	}

	// No O_NOFOLLOW: the requested parent path may contain legitimate
	// symlinks that must be followed as usual.
	requestedDir := filepath.Dir(link)
	pathFD, err := unix.Open(requestedDir, pinnedDirFlags, 0)
	if err != nil {
		return fmt.Errorf("failed to reopen requested symlink parent %s while confirming publication: %w",
			requestedDir, err)
	}
	defer func() {
		if closeErr := unix.Close(pathFD); closeErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("failed to close requested symlink parent fd: %w", closeErr))
		}
	}()

	var pinnedStat, pathStat unix.Stat_t
	if err := unix.Fstat(parentFD, &pinnedStat); err != nil {
		return fmt.Errorf("failed to stat pinned symlink parent: %w", err)
	}
	if err := unix.Fstat(pathFD, &pathStat); err != nil {
		return fmt.Errorf("failed to stat requested symlink parent: %w", err)
	}
	if pinnedStat.Dev != pathStat.Dev || pinnedStat.Ino != pathStat.Ino {
		return fmt.Errorf("requested symlink parent %s no longer refers to the pinned directory while publishing",
			requestedDir)
	}
	return nil
}
