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

// Package link exposes storage directories through symlinks or Linux bind mounts.
package link

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

const (
	// ModeSymlink exposes a source directory through a user-visible symlink.
	ModeSymlink = "symlink"
	// ModeBindMount exposes a source as a real directory in the current mount
	// namespace. Teardown is owned by the runtime; this package does not unmount.
	ModeBindMount = "bind_mount"
)

var (
	// ErrBindMountPermanentFailure marks a bind mount error that retrying cannot
	// change, such as a parameter or path conflict. See ErrBindMountPermission,
	// ErrBindMountUnsupported, and ErrBindMountInvalidPath for the split reasons:
	// all four are settled, and once the split codes exist exit 2 only means
	// "settled, reason unspecified".
	ErrBindMountPermanentFailure = errors.New("permanent bind mount failure")
	// ErrBindMountInvalidPath marks a target or link path that can never serve its
	// mount role: empty, over the component or byte bounds, unnormalizable, a
	// symlink acting as the mount point, or a non-directory. These are caller-
	// fixable path errors; the CLI maps them to exit code 6 so the executor can
	// answer 400 instead of 500. Sites producing this sentinel must also wrap
	// ErrBindMountPermanentFailure with the split sentinel first, so in-package
	// callers that only know the umbrella still treat the error as settled.
	ErrBindMountInvalidPath = errors.New("invalid bind mount path")
	// ErrBindMountTargetNotReady means the CSI mount has not propagated into the
	// current namespace yet. The CLI maps it to exit 3 so callers can retry.
	ErrBindMountTargetNotReady = errors.New("bind mount target is not ready")
	// ErrBindMountPermission means a capability the mount needs is unavailable in
	// this process or mount namespace: missing CAP_SYS_ADMIN, a read-only
	// namespace, or a read-only source filesystem. The CLI maps it to exit 4 so
	// callers can tell "fix the pod privileges" apart from "kernel lacks support".
	ErrBindMountPermission = errors.New("bind mount needs a privilege this process lacks")
	// ErrBindMountUnsupported means the kernel cannot provide the mount semantics
	// required: mount_setattr is missing while nested mounts exist, or the kernel
	// rejects the flag set. The CLI maps it to exit 5.
	ErrBindMountUnsupported = errors.New("bind mount semantics unsupported on this kernel")
	// The split sentinels above are still settled verdicts: producing sites must
	// wrap ErrBindMountPermanentFailure as well, split sentinel first, so
	// in-package Go callers that only match the umbrella keep treating them as
	// terminal. This covers the in-process error chain only; across processes the
	// CLI exit status is a single number, so executors must recognize the split
	// codes or they will retry a settled verdict until the budget is spent.
	// ErrSymlinkPermanent marks a symlink error that retrying cannot change, such
	// as a link conflicting with an existing file or non-empty directory. The CLI
	// exit code stays 1 for now; this is a classification anchor only.
	ErrSymlinkPermanent = errors.New("permanent symlink failure")
	// ErrSymlinkTargetNotReady means the directory a symlink would point at is not
	// ready yet and the caller may retry. Like above, it does not change the exit
	// code today; it only provides structured classification.
	ErrSymlinkTargetNotReady = errors.New("symlink target is not ready")
)

// AttachOptions selects how a directory is exposed.
type AttachOptions struct {
	// Mode accepts symlink or bind_mount; empty or unknown values use symlink.
	Mode string
}

// sanitizeLogValue strips line delimiters from request-controlled values so a
// caller-supplied path cannot forge log lines in the streams the control
// plane collects.
func sanitizeLogValue(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\n", ""), "\r", "")
}

// Attach exposes target at link using the requested mode. After success,
// accessing link accesses the source directory through the selected mechanism.
func Attach(target, link string, opts AttachOptions) error {
	switch strings.ToLower(strings.TrimSpace(opts.Mode)) {
	case ModeBindMount:
		return CreateBindMount(target, link)
	case ModeSymlink, "":
		return CreateSymlink(target, link)
	default:
		log.Printf("Unrecognized link mode: %s, fallback to %s", sanitizeLogValue(opts.Mode), ModeSymlink)
		return CreateSymlink(target, link)
	}
}

// normalizeLinkPath converts link to an absolute cleaned path and rejects empty
// paths and the filesystem root.
func normalizeLinkPath(link string) (string, error) {
	if link == "" {
		return "", fmt.Errorf("link path cannot be empty")
	}

	link, err := filepath.Abs(filepath.Clean(link))
	if err != nil {
		return "", fmt.Errorf("failed to normalize link path: %w", err)
	}
	if link == string(filepath.Separator) {
		return "", fmt.Errorf("link path cannot be the filesystem root")
	}
	return link, nil
}

// validateTargetDir requires an existing source directory. Error wording is
// matched by callers, so sentinels are appended at the end and the existing
// prefixes and keywords must not change.
func validateTargetDir(target string) error {
	// target is normalized before first use, but keep the sink-side guard so
	// the stat can never act on a path with a parent escape.
	if strings.Contains(target, "..") {
		return fmt.Errorf("target path must not contain ..: %s: %w", target, ErrSymlinkPermanent)
	}
	stat, err := os.Stat(target)
	if os.IsNotExist(err) {
		return fmt.Errorf("target does not exist: %s: %w", target, ErrSymlinkTargetNotReady)
	} else if err != nil {
		return fmt.Errorf("failed to stat target: %v: %w", err, ErrSymlinkPermanent)
	}
	if !stat.IsDir() {
		return fmt.Errorf("target is not a directory: %s: %w", target, ErrSymlinkPermanent)
	}
	return nil
}
