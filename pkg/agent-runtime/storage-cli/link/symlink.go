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
	"path/filepath"
)

// CreateSymlink exposes an existing source directory at a validated destination.
// It may replace an incorrect symlink or an empty directory, but never a file or
// a non-empty directory. Parent directories must be controlled by the runtime.
func CreateSymlink(target, link string) (retErr error) {
	// Validate raw input before Abs/Clean can hide relative paths or '..' segments.
	// Preserve the mountpath classification for the caller's exit-code mapping.
	rawLink := link
	if err := ValidateUserMountPath(rawLink); err != nil {
		return err
	}

	if target == "" {
		return fmt.Errorf("target path cannot be empty")
	}
	target, err := filepath.Abs(filepath.Clean(target))
	if err != nil {
		return fmt.Errorf("failed to normalize target path: %w", err)
	}

	// Normalize link before deriving the shared lock key.
	link, err = normalizeLinkPath(link)
	if err != nil {
		return err
	}
	if target == link {
		return fmt.Errorf("target and link must be different paths")
	}

	// Acquire the cross-process lock before the idempotency check. Best-effort by
	// default: lock infrastructure faults only warn and never block the operation.
	lock, err := acquirePathLockBestEffort(link)
	if err != nil {
		return err
	}
	defer releasePathLock(&retErr, lock)

	// Revalidate the raw path under the lock, before any target check or filesystem
	// mutation: PATH or parent symlinks may have changed since the entry precheck.
	if err := ValidateUserMountPath(rawLink); err != nil {
		return err
	}

	// Check if target exists and is a directory
	if err := validateTargetDir(target); err != nil {
		return err
	}

	return createSymlinkEntry(target, link)
}
