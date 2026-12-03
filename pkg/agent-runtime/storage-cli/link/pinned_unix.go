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
	"strings"

	"golang.org/x/sys/unix"
)

// beforePinFn is the injectable entry before pinning the parent: tests use it
// to replace the path after the under-lock recheck, reproducing the race
// window between validation and landing; production keeps it nil.
var beforePinFn func()

// maxFollowedLinks matches the number of symlinks the kernel allows following
// in one path resolution (MAXSYMLINKS).
const maxFollowedLinks = 40

// mkdirOp is the shared os.PathError operation label for the directory
// creation failures this file reports in os.MkdirAll-compatible wording.
const mkdirOp = "mkdir"

// pinnedDir is the deepest existing directory reached the way os.MkdirAll
// resolves. fd pins that directory; missing holds the components below it
// that do not exist yet and are created later.
type pinnedDir struct {
	fd      int
	path    string
	missing []string
}

// walkExistingDir opens the existing part of dir level by level from the
// root, creating nothing.
//
// Symlinks in the parent path are followed as usual: that is the existing
// semantics of the string-path implementation (os.MkdirAll/os.Lstat), and
// legacy paths may depend on it. On failure it returns the same error
// os.MkdirAll would give on the same directory tree (same Op, Path, and
// errno), so the caller's error wording stays unchanged.
func walkExistingDir(dir string) (pinnedDir, error) {
	dir = filepath.Clean(dir)
	fd, err := unix.Open("/", pinnedDirFlags, 0)
	if err != nil {
		return pinnedDir{}, &os.PathError{Op: "open", Path: "/", Err: err}
	}
	components := pathComponents(dir)
	prefix := ""
	// The kernel limits the total number of links followed across one path
	// resolution, not a per-component count, so the whole walk shares one
	// budget.
	followed := 0
	for i, name := range components {
		prefix += "/" + name
		next, err := unix.Openat(fd, name, pinnedDirFlags|unix.O_NOFOLLOW, 0)
		switch {
		case err == nil:
			_ = unix.Close(fd)
			fd = next
		case errors.Is(err, unix.ENOENT):
			// Components below it cannot exist either; leave them for
			// createMissingDirs to create at the same position.
			return pinnedDir{fd: fd, path: dir, missing: components[i:]}, nil
		case (errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR)) && isSymlinkAt(fd, name):
			next, err = resolveLinkAt(fd, name, prefix, &followed)
			_ = unix.Close(fd)
			if err != nil {
				return pinnedDir{}, err
			}
			fd = next
		default:
			_ = unix.Close(fd)
			return pinnedDir{}, &os.PathError{Op: mkdirOp, Path: prefix, Err: err}
		}
	}
	return pinnedDir{fd: fd, path: dir}, nil
}

// resolveLinkAt resolves the symlink named name under dirfd to a pinned
// directory. Nested links keep being followed per kernel semantics and count
// against the walk's link budget. Ownership of dirfd stays with the caller.
//
// Failure errors align with os.MkdirAll: when the whole chain resolves but
// the endpoint is not a directory, its Stat fast path reports ENOTDIR; any
// other resolution failure (dangling, no permission, loop) makes it call
// Mkdir on origin itself, and since origin already exists as a link, that
// reports EEXIST. Both carry origin as Path.
func resolveLinkAt(dirfd int, name, origin string, followed *int) (int, error) {
	fd, err := unix.Openat(dirfd, ".", pinnedDirFlags, 0)
	if err != nil {
		return -1, &os.PathError{Op: mkdirOp, Path: origin, Err: unix.EEXIST}
	}
	pending := []string{name}
	for len(pending) > 0 {
		component := pending[0]
		pending = pending[1:]
		if component == "" || component == "." {
			continue
		}
		next, err := unix.Openat(fd, component, pinnedDirFlags|unix.O_NOFOLLOW, 0)
		if err == nil {
			_ = unix.Close(fd)
			fd = next
			continue
		}
		if (errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR)) && isSymlinkAt(fd, component) {
			*followed++
			target, readErr := readLinkAt(fd, component)
			if *followed > maxFollowedLinks || readErr != nil {
				_ = unix.Close(fd)
				return -1, &os.PathError{Op: mkdirOp, Path: origin, Err: unix.EEXIST}
			}
			if filepath.IsAbs(target) {
				root, openErr := unix.Open("/", pinnedDirFlags, 0)
				if openErr != nil {
					_ = unix.Close(fd)
					return -1, &os.PathError{Op: mkdirOp, Path: origin, Err: unix.EEXIST}
				}
				_ = unix.Close(fd)
				fd = root
			}
			targetComponents := pathComponents(target)
			if strings.HasSuffix(target, "/") {
				// A trailing slash demands a directory, equivalent to appending
				// a "." component.
				targetComponents = append(targetComponents, ".")
			}
			pending = append(targetComponents, pending...)
			continue
		}
		_ = unix.Close(fd)
		if errors.Is(err, unix.ENOTDIR) && len(pending) == 0 {
			return -1, &os.PathError{Op: mkdirOp, Path: origin, Err: unix.ENOTDIR}
		}
		return -1, &os.PathError{Op: mkdirOp, Path: origin, Err: unix.EEXIST}
	}
	return fd, nil
}

// revalidatePinned reruns the user-path validation against the real location
// reported by the kernel.
//
// Both the entry and the under-lock recheck validate the string path; if the
// path was replaced while pinning the parent, the walk landed on a different
// directory, and only the kernel-reported location can reveal that. When the
// path was untouched, this validates the same location the entry check
// resolved, the verdict is identical, and legacy requests are unaffected.
// When the real location is unavailable, fall back to the original behavior:
// warn only.
//
//nolint:unused // consumed only by the linux-only bindmount path; see bindmount_linux.go
func revalidatePinned(pinned pinnedDir, name string) error {
	_, err := validatedPinnedParent(pinned, name)
	return err
}

// validatedPinnedParent performs the same validation as revalidatePinned and
// returns the parent location used for it: the kernel-rendered path of the
// existing ancestors plus the not-yet-created components, excluding name.
// The baseline is computed before validation, so a later move of the
// directory cannot pass the moved location off as the new baseline. When the
// real location is unavailable, keep the original degradation and return an
// empty baseline; the caller then appends no confirmation.
func validatedPinnedParent(pinned pinnedDir, name string) (string, error) {
	rendered, err := renderedPath(pinned.fd)
	if err != nil {
		log.Printf("Warning: cannot resolve the pinned parent of %s, keeping the string-path verdict: %v",
			sanitizeLogValue(filepath.Join(pinned.path, name)), err)
		return "", nil
	}
	parentPath := filepath.Join(append([]string{rendered}, pinned.missing...)...)
	if err := ValidateUserMountPath(filepath.Join(parentPath, name)); err != nil {
		return "", err
	}
	return parentPath, nil
}

// createMissingDirs creates the missing components under the pinned directory
// at the same positions and with the same permissions as os.MkdirAll, and
// returns the fd of the deepest directory. It takes over pinned.fd: on
// success the returned fd is closed by the caller; on failure everything is
// already closed. New components are opened by name without following
// symlinks, so a link inserted after validation cannot change the landing
// spot.
func createMissingDirs(pinned pinnedDir) (int, error) {
	fd := pinned.fd
	existing := pinned.path
	for range pinned.missing {
		existing = filepath.Dir(existing)
	}
	for i, name := range pinned.missing {
		componentPath := filepath.Join(append([]string{existing}, pinned.missing[:i+1]...)...)
		if len(componentPath) >= pathMax {
			// *at calls never pass the whole path, so apply the kernel's path
			// length limit here: os.MkdirAll reports ENAMETOOLONG at exactly
			// this level after creating the shorter components.
			_ = unix.Close(fd)
			return -1, &os.PathError{Op: mkdirOp, Path: componentPath, Err: unix.ENAMETOOLONG}
		}
		mkdirErr := unix.Mkdirat(fd, name, 0755)
		if mkdirErr != nil && !errors.Is(mkdirErr, unix.EEXIST) {
			_ = unix.Close(fd)
			return -1, &os.PathError{Op: mkdirOp, Path: componentPath, Err: mkdirErr}
		}
		next, err := unix.Openat(fd, name, pinnedDirFlags|unix.O_NOFOLLOW, 0)
		_ = unix.Close(fd)
		if err != nil {
			if mkdirErr != nil {
				// Same as os.MkdirAll: when the name is taken by a
				// non-directory, report Mkdir's EEXIST.
				return -1, &os.PathError{Op: mkdirOp, Path: componentPath, Err: mkdirErr}
			}
			return -1, &os.PathError{Op: mkdirOp, Path: componentPath, Err: err}
		}
		fd = next
	}
	return fd, nil
}

// countDirEntriesAt counts the directory entries of name through the pinned
// parent without following symlinks. It lists the way os.ReadDir does, and
// listing failures behave the same as the original implementation.
func countDirEntriesAt(parentFD int, name, path string) (int, error) {
	// path only names the directory in diagnostics; parentFD plus name select
	// what is opened. Keep parent escapes out of it regardless.
	if strings.Contains(path, "..") {
		return 0, fmt.Errorf("directory path must not contain ..: %s", path)
	}
	fd, err := unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, &os.PathError{Op: "open", Path: path, Err: err}
	}
	dir := os.NewFile(uintptr(fd), path)
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return 0, err
	}
	return len(entries), nil
}

// readLinkAt reads the content of the symlink named name under parentFD.
func readLinkAt(parentFD int, name string) (string, error) {
	for size := 256; size <= 64<<10; size *= 2 {
		buf := make([]byte, size)
		n, err := unix.Readlinkat(parentFD, name, buf)
		if err != nil {
			return "", err
		}
		if n < size {
			return string(buf[:n]), nil
		}
	}
	return "", unix.ENAMETOOLONG
}

// isSymlinkAt reports whether the entry named name under parentFD is a
// symlink.
func isSymlinkAt(parentFD int, name string) bool {
	var stat unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false
	}
	return stat.Mode&unix.S_IFMT == unix.S_IFLNK
}

// pathComponents splits a path into components for level-by-level opening,
// dropping empty ones.
func pathComponents(path string) []string {
	var components []string
	for _, component := range strings.Split(path, "/") {
		if component != "" {
			components = append(components, component)
		}
	}
	return components
}
