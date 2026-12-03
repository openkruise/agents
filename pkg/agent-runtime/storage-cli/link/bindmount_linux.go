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
	"bufio"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Bind mount path bounds: the component limit caps the resource cost of the
// per-component walk, and the byte limit is the Linux kernel's PATH_MAX.
const (
	maxBindMountPathComponents = 128
	maxBindMountPathBytes      = 4096
)

// validateBindMountPathBounds checks the component and byte bounds of a raw
// path before any Abs/Clean or filesystem work: an over-limit path can never
// complete a mount, and refusing early keeps malicious input from consuming
// CPU, memory, and log capacity in later steps. The verdict always carries
// ErrBindMountInvalidPath together with the umbrella sentinel.
func validateBindMountPathBounds(path string) error {
	if components := strings.Split(strings.TrimPrefix(path, "/"), "/"); len(components) > maxBindMountPathComponents {
		return fmt.Errorf("%w: %w: mount point path exceeds the %d component limit (%d components)",
			ErrBindMountInvalidPath, ErrBindMountPermanentFailure, maxBindMountPathComponents, len(components))
	}
	if len(path) >= maxBindMountPathBytes {
		return fmt.Errorf("%w: %w: mount point path exceeds the %d byte limit (%d bytes)",
			ErrBindMountInvalidPath, ErrBindMountPermanentFailure, maxBindMountPathBytes, len(path))
	}
	return nil
}

// CreateBindMount recursively exposes a CSI source mount at a user destination.
// It requires CAP_SYS_ADMIN and affects only the current mount namespace. Existing
// destination contents are hidden, not deleted. The runtime owns mount teardown
// and must prevent untrusted processes from changing destination parents.
func CreateBindMount(target, link string) (retErr error) {
	// Validate raw input before Abs/Clean can hide relative paths or '..' segments.
	// Preserve the policy sentinel so unsafe paths (exit 64) take precedence over
	// permanent failures (exit 2).
	rawLink := link
	if err := ValidateUserMountPath(rawLink); err != nil {
		return err
	}
	// Path bounds come right after the policy check and before any normalization:
	// an over-limit target or link can never complete a mount, so refuse it before
	// Abs/Clean and log handling consume resources on malicious input.
	if err := validateBindMountPathBounds(rawLink); err != nil {
		return err
	}
	if err := validateBindMountPathBounds(target); err != nil {
		return err
	}
	link, err := normalizeLinkPath(link)
	if err != nil {
		return fmt.Errorf("%w: %w: %w", ErrBindMountInvalidPath, ErrBindMountPermanentFailure, err)
	}
	target, err = normalizeBindMountTarget(target)
	if err != nil {
		return err
	}
	if target == link {
		return fmt.Errorf("%w: %w: target and link must be different paths",
			ErrBindMountInvalidPath, ErrBindMountPermanentFailure)
	}

	// Acquire the cross-process lock before the idempotency check. Best-effort by
	// default: lock infrastructure faults only warn and never block the mount.
	lock, err := acquirePathLockBestEffort(link)
	if err != nil {
		return err
	}
	defer releasePathLock(&retErr, lock)

	// Revalidate the raw path under the lock, before the target readiness check and
	// any filesystem mutation: unsafe paths must be refused as policy violations
	// before target-not-ready (exit 3), and PATH or parent symlinks may have changed
	// since the entry precheck.
	if err := ValidateUserMountPath(rawLink); err != nil {
		return err
	}

	// Only a target that is already a mount point in this namespace can serve as a
	// bind source. Checking directory existence alone would bind an ordinary
	// directory before propagation completes and wrongly report success.
	if err := validateBindMountTarget(target); err != nil {
		return err
	}

	// Avoid stacking repeated mounts at the same destination. A hit is not
	// completion: the existing mount's attributes are re-verified, see
	// ensureExistingBindMountHardened.
	mounted, err := isBindMounted(target, link)
	if err != nil {
		return err
	}
	if mounted {
		return ensureExistingBindMountHardened(target, link)
	}

	// Refuse a destination already occupied by another mount instead of stacking.
	if err := rejectMountedLink(link); err != nil {
		return err
	}

	if beforePinFn != nil {
		beforePinFn()
	}
	// A bind mount destination must be an existing directory. The mount point is
	// opened through a pinned parent and mount(2) acts on its descriptor: a path
	// replaced after the under-lock recheck cannot change where the mount lands.
	point, err := openBindMountPoint(link)
	if err != nil {
		return err
	}
	defer point.close()

	// MS_REC includes nested source mounts at the destination.
	if err := createMountFn(target, "/proc/self/fd/"+strconv.Itoa(point.fd), "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		switch {
		case errors.Is(err, syscall.ENOENT):
			// Propagation or teardown may remove the source between the readiness
			// check and the mount.
			return fmt.Errorf("%w: target disappeared before bind mount %s to %s: %v",
				ErrBindMountTargetNotReady, target, link, err)
		case errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EROFS):
			// Missing CAP_SYS_ADMIN, a read-only mount namespace, or a read-only
			// filesystem: unrelated to the path, so classify as permission. A
			// read-only namespace reports exactly EROFS from mount(2); letting it
			// fall through to default would burn the retry budget on a doomed
			// attach with an unclassified error.
			return fmt.Errorf("%w: %w: failed to bind mount %s to %s: %v",
				ErrBindMountPermission, ErrBindMountPermanentFailure, target, link, err)
		case errors.Is(err, syscall.EINVAL):
			// EINVAL means the kernel rejected this parameter and path combination:
			// a caller-fixable invalid path (exit 6). ENOTDIR keeps the plain
			// permanent (exit 2) classification.
			return fmt.Errorf("%w: %w: failed to bind mount %s to %s: %v",
				ErrBindMountInvalidPath, ErrBindMountPermanentFailure, target, link, err)
		case errors.Is(err, syscall.ENOTDIR):
			return fmt.Errorf("%w: failed to bind mount %s to %s: %v",
				ErrBindMountPermanentFailure, target, link, err)
		default:
			return fmt.Errorf("failed to bind mount %s to %s: %w", target, link, err)
		}
	}

	// A successful mount crosses the commit boundary: any later failure must tear
	// the mount down, otherwise the caller gets an error but keeps an unhardened
	// mount, which is worse than no mount. Reopen through the same pinned parent:
	// point.fd pins the covered directory, while mountedFD must refer to the new
	// mount just stacked on top.
	mountedFD, err := unix.Openat(point.parentFD, point.name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		// Without an fd there is no mount ID to compare, so tear down by path; the
		// window another process can stack into is the single syscall between mount
		// and open.
		return detachMount(link, link, fmt.Errorf("failed to open bind mount point %s after mount: %w", link, err))
	}
	defer func() {
		if closeErr := unix.Close(mountedFD); closeErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("failed to close bind mount point fd for %s: %w", link, closeErr))
		}
	}()

	if err := validateBindMountedFD(target, link, mountedFD); err != nil {
		// Identity unproven: do not roll back, leave everything in place. The
		// invalid path sentinel maps to exit 6 so the executor answers 400.
		return err
	}

	// Hardening and verification are fd-based: after the mount, link may be
	// renamed or stacked on, and path-based operations would hit someone else's
	// mount.
	if err := hardenBindMountFn(mountedFD, link); err != nil {
		return rollbackBindMount(mountedFD, link, err)
	}
	if err := verifyPinnedMount(mountedFD, link); err != nil {
		return rollbackBindMount(mountedFD, link, err)
	}

	log.Printf("Bind mount created: %s --> %s", sanitizeLogValue(link), sanitizeLogValue(target))
	return nil
}

// normalizeBindMountTarget converts target to the absolute cleaned path that
// mountinfo uses.
func normalizeBindMountTarget(target string) (string, error) {
	if strings.TrimSpace(target) == "" {
		return "", fmt.Errorf("%w: %w: target path cannot be empty", ErrBindMountInvalidPath, ErrBindMountPermanentFailure)
	}

	normalized, err := filepath.Abs(filepath.Clean(target))
	if err != nil {
		return "", fmt.Errorf("%w: %w: failed to normalize target path: %v", ErrBindMountInvalidPath, ErrBindMountPermanentFailure, err)
	}
	return normalized, nil
}

// validateBindMountTarget requires the CSI target to have propagated into a
// mount point in the current namespace. A missing or still-ordinary directory is
// transiently not ready (exit 3); caller-fixable path errors such as a symlink
// source or a non-directory are invalid path failures (exit 6, answered as 400).
func validateBindMountTarget(target string) error {
	// target is normalized before first use, but keep the sink-side guard so
	// the Lstat below can never act on a path with a parent escape.
	if strings.Contains(target, "..") {
		return fmt.Errorf("%w: %w: target path must not contain ..: %s",
			ErrBindMountInvalidPath, ErrBindMountPermanentFailure, target)
	}
	// Lstat, not Stat: the target must be the CSI mount point itself. Following a
	// symlink would make the later exact mountinfo match never hit, disguising a
	// definite configuration error as "propagation incomplete" and spending the
	// whole retry budget.
	stat, err := os.Lstat(target)
	if os.IsNotExist(err) {
		return fmt.Errorf("%w: target does not exist: %s", ErrBindMountTargetNotReady, target)
	}
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("%w: failed to stat target %s: %v", ErrBindMountPermanentFailure, target, err)
		}
		return fmt.Errorf("failed to stat target %s: %w", target, err)
	}
	if stat.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %w: target is a symlink, not a mounted directory: %s",
			ErrBindMountInvalidPath, ErrBindMountPermanentFailure, target)
	}
	if !stat.IsDir() {
		return fmt.Errorf("%w: %w: target is not a directory: %s", ErrBindMountInvalidPath, ErrBindMountPermanentFailure, target)
	}

	mounted, err := isMountPoint(target)
	if err != nil {
		// Without the mount table the target's propagation state cannot be
		// established; treat it like "not a mount point yet" and keep it retryable
		// (exit 3). Calling it settled here would burn the propagation budget.
		return fmt.Errorf("%w: failed to check whether target %s is a mount point: %v",
			ErrBindMountTargetNotReady, target, err)
	}
	if !mounted {
		return fmt.Errorf("%w: target is not a mount point: %s", ErrBindMountTargetNotReady, target)
	}
	return nil
}

// bindMountPoint is a mount point opened through a pinned parent: fd locates it
// for mount(2), and parentFD plus name reopen the new mount through the same
// parent afterwards.
type bindMountPoint struct {
	parentFD int
	fd       int
	name     string
}

func (p *bindMountPoint) close() {
	if p.fd >= 0 {
		_ = unix.Close(p.fd)
	}
	_ = unix.Close(p.parentFD)
}

// openBindMountPoint ensures link can serve as a bind mount point and returns it
// pinned. A missing link is created; an existing non-empty directory only warns
// because a bind mount hides contents without destroying them.
//
// Symlinks in the parent path are followed as before (the string-path semantics).
// Validation is re-run against the kernel-reported real location before any
// directory is created; mkdir and mount(2) both land on the same pinned directory.
// When the path has not been tampered with, verdicts and error wording match the
// original Lstat/MkdirAll implementation.
func openBindMountPoint(link string) (*bindMountPoint, error) {
	// link is validated and normalized before first use, but keep the
	// sink-side guard so the fallback Lstat below can never act on a parent
	// escape.
	if strings.Contains(link, "..") {
		return nil, invalidPathPrepareError(fmt.Errorf("link path must not contain ..: %s", link))
	}
	linkDir, name := filepath.Dir(link), filepath.Base(link)
	pinned, err := walkExistingDir(linkDir)
	if err != nil {
		// The original implementation Lstat(link) first: when the parent path cannot
		// be walked, every case except "missing" was reported by that Lstat. Reproduce
		// the same diagnosis with one read-only Lstat, keeping the original error chain
		// (%w, not %v) so classifyPrepareError can read the errno for classification.
		if _, lstatErr := os.Lstat(link); lstatErr != nil && !os.IsNotExist(lstatErr) {
			return nil, classifyPrepareError(fmt.Errorf("failed to stat link path: %w", lstatErr))
		}
		return nil, classifyPrepareError(fmt.Errorf("failed to create bind mount point %s: %w", link, err))
	}
	if err := revalidatePinned(pinned, name); err != nil {
		_ = unix.Close(pinned.fd)
		return nil, err
	}
	createLink := len(pinned.missing) > 0
	parentFD, err := createMissingDirs(pinned)
	if err != nil {
		return nil, classifyPrepareError(fmt.Errorf("failed to create bind mount point %s: %w", link, err))
	}
	point := &bindMountPoint{parentFD: parentFD, fd: -1, name: name}

	if !createLink {
		var stat unix.Stat_t
		err := unix.Fstatat(parentFD, name, &stat, unix.AT_SYMLINK_NOFOLLOW)
		switch {
		case errors.Is(err, unix.ENOENT):
			createLink = true
		case err != nil:
			point.close()
			return nil, classifyPrepareError(fmt.Errorf("failed to stat link path: %v",
				&os.PathError{Op: "lstat", Path: link, Err: err}))
		case stat.Mode&unix.S_IFMT == unix.S_IFLNK:
			point.close()
			return nil, invalidPathPrepareError(fmt.Errorf(
				"link path exists as a symlink, cannot be used as bind mount point: %s", link))
		case stat.Mode&unix.S_IFMT != unix.S_IFDIR:
			point.close()
			return nil, invalidPathPrepareError(fmt.Errorf("link path exists as a non-directory: %s", link))
		default:
			entries, err := countDirEntriesAt(parentFD, name, link)
			if err != nil {
				point.close()
				return nil, classifyPrepareError(fmt.Errorf("failed to read directory entries: %v", err))
			}
			if entries > 0 {
				log.Printf("Warning: bind mount point is not empty: %s, %d existing entries will be shadowed after mount",
					sanitizeLogValue(link), entries)
			}
		}
	}
	if createLink {
		if err := unix.Mkdirat(parentFD, name, 0755); err != nil && !errors.Is(err, unix.EEXIST) {
			point.close()
			return nil, classifyPrepareError(fmt.Errorf("failed to create bind mount point %s: %v",
				link, &os.PathError{Op: mkdirOp, Path: link, Err: err}))
		}
	}

	point.fd, err = unix.Openat(parentFD, name, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		point.close()
		// Only reachable if the path changed again after the checks: not a permanent
		// failure, a retry re-evaluates.
		return nil, fmt.Errorf("failed to open bind mount point %s: %w", link, err)
	}
	return point, nil
}

// permanentPrepareError wraps a settled preparation failure with the permanent
// sentinel, matching the original uniform wrapping at call sites.
func permanentPrepareError(err error) error {
	return fmt.Errorf("%w: %w", ErrBindMountPermanentFailure, err)
}

// classifyPrepareError splits preparation-stage failures (walkExistingDir,
// createMissingDirs, ...) by errno:
//   - ENOTDIR/ELOOP: an intermediate component is a regular file or a symlink
//     loop; the path shape itself is unusable and retrying cannot change it, so
//     classify as invalid path (exit 6, answered as 400);
//   - EPERM/EACCES/EROFS: capability or read-only filesystem problems, classified
//     as permission (exit 4);
//   - everything else stays a plain permanent failure (exit 2). EEXIST is
//     deliberately not split: resolveLinkAt uses it for dangling parent symlinks
//     and similar cases that may recover with the environment, and settling them
//     would hurt retryable scenarios.
//
// Split sentinels are always wrapped together with the umbrella, split first, so
// in-package callers that only match the umbrella still treat them as settled.
func classifyPrepareError(err error) error {
	switch {
	case errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.ELOOP):
		return invalidPathPrepareError(err)
	case errors.Is(err, unix.EPERM), errors.Is(err, unix.EACCES), errors.Is(err, unix.EROFS):
		return fmt.Errorf("%w: %w: %w", ErrBindMountPermission, ErrBindMountPermanentFailure, err)
	default:
		return permanentPrepareError(err)
	}
}

// invalidPathPrepareError marks a settled preparation failure where the path
// cannot serve its mount role with the invalid path sentinel (wrapped with the
// umbrella, split first, same shape as permanentPrepareError): a destination
// occupied by a symlink or non-directory is a caller-fixable path error, mapped
// to exit 6 and answered as 400.
func invalidPathPrepareError(err error) error {
	return fmt.Errorf("%w: %w: %w", ErrBindMountInvalidPath, ErrBindMountPermanentFailure, err)
}

// isBindMounted reports whether link is already a bind mount of target.
// A successful bind makes both names reach the same inode, so an identical
// device plus inode number is the signal.
func isBindMounted(target, link string) (bool, error) {
	// Both paths are normalized by the sole caller before first use, but keep
	// the sink-side guards so the stats below can never act on a parent escape.
	if strings.Contains(target, "..") {
		return false, fmt.Errorf("target path must not contain ..: %s", target)
	}
	if strings.Contains(link, "..") {
		return false, fmt.Errorf("link path must not contain ..: %s", link)
	}
	// Lstat first to rule out a symlink: Stat would follow it to target, making
	// the inodes match and wrongly reporting a bind mount (for example when the
	// path was previously created in symlink mode and now switches to bind_mount).
	linkLstat, err := os.Lstat(link)
	if os.IsNotExist(err) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("failed to stat link path: %v", err)
	}
	if linkLstat.Mode()&os.ModeSymlink != 0 || !linkLstat.IsDir() {
		return false, nil
	}

	linkStat, err := os.Stat(link)
	if err != nil {
		return false, fmt.Errorf("failed to stat link path: %v", err)
	}

	targetStat, err := os.Stat(target)
	if err != nil {
		return false, fmt.Errorf("failed to stat target: %v", err)
	}

	linkSys, linkOk := linkStat.Sys().(*syscall.Stat_t)
	targetSys, targetOk := targetStat.Sys().(*syscall.Stat_t)
	if !linkOk || !targetOk {
		return false, nil
	}
	if linkSys.Dev != targetSys.Dev || linkSys.Ino != targetSys.Ino {
		return false, nil
	}

	// The inodes already match; reading the mount table only confirms for the log
	// and a read failure does not change the verdict. The under-lock guards in
	// ensureExistingBindMountHardened still refuse a directory that is not its own
	// mount.
	if isMount, err := isMountPoint(link); err != nil {
		log.Printf("Failed to check whether %s is a mount point: %v, treat it as already bind mounted "+
			"since it shares the same inode with target %s", sanitizeLogValue(link), err, sanitizeLogValue(target))
	} else if !isMount {
		log.Printf("Link path %s shares the same inode with target %s but is not a mount point", sanitizeLogValue(link), sanitizeLogValue(target))
	}
	return true, nil
}

// ensureExistingBindMountHardened re-verifies and re-hardens an existing mount
// that hit the idempotency check.
//
// A hit only says link currently reaches target (same dev+ino); it does not say
// the mount still carries nosuid/nodev, nor that its read-only/noexec attributes
// match the source. Returning nil directly would freeze a wrong-attribute mount
// forever: retries, replays, and every later Attach hit the same exit and nothing
// ever checks it again. At least three ways the attributes can already be wrong:
//
//  1. older remount fallback paths dropped inherited MS_RDONLY/MS_NOEXEC —
//     mountTreeState only checks nosuid+nodev, so such mounts read as "hardened";
//  2. privileged workload processes can MS_REMOUNT their own mount points;
//  3. a mount stacked elsewhere by path hits the same dev+ino comparison as long
//     as it points at the same target.
//
// The key difference from the creation path is failure handling: this path does
// NOT roll back. This mount was not created by this request and workload
// processes are already using it; tearing it down would suddenly swap link back
// to the hidden old directory contents, which is harder to recover from than
// leaving an unhardened mount. Failures are reported as-is for the caller to
// retry or surface.
//
// The prechecks still answer "should this mount be touched at all": first it must
// still refer to target, then it must be its own mount. A shared-inode directory
// that is no longer a mount point (unmounted, or simply the same directory) is
// refused outright, because the remount and hardening below would land on the
// parent mount carrying it.
func ensureExistingBindMountHardened(target, link string) error {
	mountedFD, err := unix.Open(link, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("failed to open existing bind mount point %s: %w", link, err)
	}
	defer func() {
		if closeErr := unix.Close(mountedFD); closeErr != nil {
			log.Printf("Failed to close existing bind mount point fd for %s: %v", sanitizeLogValue(link), closeErr)
		}
	}()

	// isBindMounted used path stats; between that and this open, link may have been
	// renamed or stacked on. Redo the dev+ino comparison on the fresh fd so
	// hardening never lands on someone else's mount.
	if err := validateExistingMountTarget(target, link, mountedFD); err != nil {
		return err
	}

	// Then confirm link is its own mount: a shared-inode ordinary directory would
	// send the remount and hardening below onto the parent mount carrying it.
	if err := validateExistingMountPoint(link, mountedFD); err != nil {
		return err
	}

	// Restore inherited read-only/noexec before reading "already hardened":
	// mountTreeState only checks nosuid+nodev, and treating its verdict as "all
	// attributes correct" would skip this step.
	if err := restoreInheritedAccessFlags(target, mountedFD, link); err != nil {
		return err
	}

	_, hardened, err := mountTreeState(mountedFD)
	if err != nil {
		// Without the mount table there is no verdict. Return an unclassified error
		// for the caller to retry; assuming "hardened" is exactly the failure this
		// function exists to prevent.
		return fmt.Errorf("failed to read mount state of existing bind mount at %s: %w", link, err)
	}
	if hardened {
		log.Printf("Bind mount already exists and is hardened: %s --> %s", sanitizeLogValue(link), sanitizeLogValue(target))
		return nil
	}

	// Like the creation path, hardening acts on the fd: link may be renamed after
	// this point.
	if err := hardenBindMountFn(mountedFD, link); err != nil {
		return err
	}
	log.Printf("Re-hardened existing bind mount: %s --> %s", sanitizeLogValue(link), sanitizeLogValue(target))
	return nil
}

// validateExistingMountTarget re-verifies that the idempotent-hit mount still
// refers to target. isBindMounted used path stats, and link may have been renamed
// or stacked on before the caller opens the fd, so redo the dev+ino comparison on
// the fd: hardening the wrong mount cannot be undone.
func validateExistingMountTarget(target, link string, mountedFD int) error {
	targetFD, err := unix.Open(target, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("failed to open bind mount target %s: %w", target, err)
	}
	defer func() { _ = unix.Close(targetFD) }()

	var mountedStat, targetStat unix.Stat_t
	if err := unix.Fstat(mountedFD, &mountedStat); err != nil {
		return fmt.Errorf("failed to stat existing bind mount point %s: %w", link, err)
	}
	if err := unix.Fstat(targetFD, &targetStat); err != nil {
		return fmt.Errorf("failed to stat bind mount target %s: %w", target, err)
	}

	if mountedStat.Dev != targetStat.Dev || mountedStat.Ino != targetStat.Ino {
		// No domain sentinel: a rename disturbed the comparison at hit time, and a
		// retry re-reads both sides before deciding. Settling here would turn a
		// transient race into a permanent failure.
		return fmt.Errorf("existing bind mount point %s no longer refers to target %s", link, target)
	}
	return nil
}

// validateExistingMountPoint confirms the idempotent-hit link is itself a mount
// point.
//
// Not isMountPoint: it compares the fifth mountinfo field as an exact string and
// does not resolve parent symlinks (see the known limitation in rejectMountedLink),
// so it misses real mounts on such paths — and the miss direction here ("treat a
// real mount as absent") would hurt normal replays. Compare mount IDs instead:
// when link is its own mount, its mount ID necessarily differs from the parent
// directory's, regardless of how the path is written.
//
// A "not a mount point" verdict must stop the flow. Equal dev+ino only says link
// and target reach the same inode; the mount may have been unmounted by someone
// else (or never existed), leaving link as an ordinary shared-inode directory —
// the fd then sits on the larger mount carrying it, and remount/hardening would
// modify that mount (for example all of /tmp) instead of the layer this request
// cares about.
//
// No domain sentinel: a retry redoes the idempotency check, and if the mount is
// truly gone the creation path runs.
func validateExistingMountPoint(link string, mountedFD int) error {
	mountedID, err := mountIDFromFD(mountedFD)
	if err != nil {
		return fmt.Errorf("failed to read the mount ID of existing bind mount at %s: %w", link, err)
	}

	parentDir := filepath.Dir(link)
	parentFD, err := unix.Open(parentDir, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("failed to open the parent directory of %s: %w", link, err)
	}
	defer func() { _ = unix.Close(parentFD) }()

	parentID, err := mountIDFromFD(parentFD)
	if err != nil {
		return fmt.Errorf("failed to read the mount ID of %s: %w", parentDir, err)
	}
	if mountedID == parentID {
		return fmt.Errorf("existing bind mount point %s is not a mount point: mount ID %d belongs to %s, "+
			"so hardening it would modify the surrounding mount instead", link, mountedID, parentDir)
	}
	return nil
}

// rejectMountedLink refuses to stack another bind mount on a link that is
// already a mount point.
//
// The isBindMounted idempotency check must run first: a link already carrying
// the same target is the success path, and only "the mount belongs to someone
// else" reaches here. After stacking, the user sees the new target's contents
// while the original mount is hidden and invisible; any umount that removes
// the top of the stack swaps the directory contents back to the old ones.
//
// Known limitation: isMountPoint does an exact string comparison against the
// fifth mountinfo field, while link has only been through filepath.Abs/Clean
// (normalizeLinkPath) at this point, so parent symlinks are unresolved.
// ValidateUserMountPath does resolve parents, but its result is only used for
// the protected-directory comparison and never returns the resolved path, so
// it cannot close this gap. If link's parent path contains a symlink, the
// match fails and the check misses the mount; a full fix would require
// normalizeLinkPath to also return the parent-resolved result and change the
// pathlock lock key accordingly (pathlock_unix.go derives its lock key from
// the same normalizeLinkPath, and changing the key would split existing lock
// files), which is out of scope here.
func rejectMountedLink(link string) error {
	mounted, err := isMountPoint(link)
	if err != nil {
		return fmt.Errorf("failed to check whether link %s is already a mount point: %v", link, err)
	}
	if mounted {
		// Name the occupant: this verdict has no automatic recovery path, and a
		// mount left by an earlier publish of the same volume (the CSI mount was
		// rebuilt with a new device or inode, so the idempotency check above no
		// longer recognizes it) looks exactly like a mount placed by someone
		// else. Naming it is the only way operators can tell the two apart
		// without logging into the pod.
		occupant := mountPointOccupant(link)
		if occupant == "" {
			occupant = "an unidentified mount"
		}
		return fmt.Errorf("%w: %w: link %s is already a mount point for a different target (%s); "+
			"a stale publish of the same volume needs the unmount lifecycle, "+
			"any other mount must be removed by its owner",
			ErrBindMountInvalidPath, ErrBindMountPermanentFailure, link, occupant)
	}
	return nil
}

// isMountPoint reports via /proc/self/mountinfo whether path is a mount point
// in the current namespace.
func isMountPoint(path string) (bool, error) {
	file, err := os.Open(mountInfoPath)
	if err != nil {
		return false, err
	}
	defer file.Close()

	return isMountPointFromReader(file, path)
}

// mountIDFromFD resolves the mount ID of the mount that fd refers to.
// It prefers statx's STATX_MNT_ID; on kernels without support it falls back to
// scanning the mnt_id line of /proc/self/fdinfo.
func mountIDFromFD(fd int) (uint64, error) {
	var stat unix.Statx_t
	statxErr := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &stat)
	if statxErr == nil && stat.Mask&unix.STATX_MNT_ID != 0 {
		return stat.Mnt_id, nil
	}

	fdInfoPath := "/proc/self/fdinfo/" + strconv.Itoa(fd)
	file, err := os.Open(fdInfoPath) // #nosec G304 -- fixed procfs path built from our own numeric fd
	if err != nil {
		return 0, errors.Join(statxErr, fmt.Errorf("failed to open %s: %w", fdInfoPath, err))
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		raw, ok := strings.CutPrefix(scanner.Text(), "mnt_id:")
		if !ok {
			continue
		}
		id, parseErr := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
		if parseErr != nil {
			return 0, fmt.Errorf("failed to parse mount ID from %s: %w", fdInfoPath, parseErr)
		}
		return id, nil
	}
	if err := scanner.Err(); err != nil {
		return 0, fmt.Errorf("failed to read mount ID from %s: %w", fdInfoPath, err)
	}
	return 0, errors.Join(statxErr, fmt.Errorf("no mount ID found in %s", fdInfoPath))
}

// mountTreeState reports whether the mount fd refers to has nested mounts and
// whether the whole subtree is hardened (nosuid+nodev).
func mountTreeState(fd int) (hasNested, hardened bool, err error) {
	rootID, err := mountIDFromFD(fd)
	if err != nil {
		return false, false, err
	}

	file, err := os.Open(mountInfoPath)
	if err != nil {
		return false, false, err
	}
	defer file.Close()

	entries, err := mountInfoEntriesFromReader(file)
	if err != nil {
		return false, false, err
	}
	return mountTreeStateFromEntries(rootID, entries)
}

// verifyPinnedMount confirms that link still points at the mount pinned by fd.
// Reads that cannot decide are treated as consistent: refusing on a failed
// probe would turn a transient fault into the very leftover mount this check
// exists to prevent, while the fd remains a safe unmount target.
func verifyPinnedMount(mountedFD int, link string) error {
	expected, err := mountIDFromFD(mountedFD)
	if err != nil {
		return nil
	}

	pathFD, err := unix.Open(link, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil
	}
	defer unix.Close(pathFD)

	current, err := mountIDFromFD(pathFD)
	if err != nil {
		return nil
	}
	if current == expected {
		return nil
	}
	// No domain sentinel: the stacked mount may be removed, and a retry will
	// re-read both IDs and decide again.
	return fmt.Errorf("link now carries mount %d instead of mount %d this request installed; "+
		"another process stacked a mount on top, so detaching would remove theirs instead",
		current, expected)
}

// validateBindMountedFD compares whether the reopened mount descriptor and
// target refer to the same data. Between mount(2) and Open(link) another
// process may stack a foreign mount onto link, in which case the reopen picks
// up someone else's mount: hardening would modify it, and rollback on failure
// would even unmount it. On a mismatch the caller must not roll back — it
// cannot prove the descriptor belongs to this request. A leftover mount is
// recoverable; a deleted third-party mount is not. The next attach re-probes
// through the idempotency/occupancy branches.
func validateBindMountedFD(target, link string, mountedFD int) error {
	var mountedStat unix.Stat_t
	if err := unix.Fstat(mountedFD, &mountedStat); err != nil {
		return fmt.Errorf("failed to stat mounted bind point fd for %s: %w", link, err)
	}
	targetFD, err := unix.Open(target, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("failed to reopen bind mount target %s to verify the mounted descriptor: %w",
			target, err)
	}
	defer unix.Close(targetFD)
	var targetStat unix.Stat_t
	if err := unix.Fstat(targetFD, &targetStat); err != nil {
		return fmt.Errorf("failed to stat bind mount target %s: %w", target, err)
	}
	if mountedStat.Dev != targetStat.Dev || mountedStat.Ino != targetStat.Ino {
		// The reopened descriptor does not refer to this request's target: the
		// mount landing spot has been replaced, and retrying will not make the
		// stacked mount disappear on its own. Carry the invalid-path sentinel
		// (exit 6, answered as HTTP 400) so the caller can surface a
		// caller-fixable path error for this scenario.
		return fmt.Errorf("%w: %w: opened bind mount point at %s does not refer to target %s; another process may "+
			"have stacked a mount on top, so the mount is left in place because detaching it would remove theirs",
			ErrBindMountInvalidPath, ErrBindMountPermanentFailure, link, target)
	}
	return nil
}

// detachMount unmounts and then returns cause; a failed unmount produces an
// internal-consistency error.
//
// On unmount failure the cause's domain sentinel must **not** be preserved: a
// leftover mount is an internal-consistency problem, not a caller-fixable path
// error, and mapping it to a terminal state would stop the caller's retries
// while the problem persists.
func detachMount(unmountPath, link string, cause error) error {
	if err := syscall.Unmount(unmountPath, syscall.MNT_DETACH); err != nil {
		return fmt.Errorf("bind mount at %s failed (%v), and rollback also failed: %w", link, cause, err)
	}
	return cause
}

// rollbackBindMount tears down the mount that fd refers to and returns cause.
//
// The descriptor, not the path, decides what gets torn down: a mount stacked
// on top would be removed by a path-based umount while this request's mount
// stays hidden underneath. A leftover mount is recoverable; wrongly removing
// someone else's mount is not.
func rollbackBindMount(mountedFD int, link string, cause error) error {
	if err := verifyPinnedMount(mountedFD, link); err != nil {
		return fmt.Errorf("bind mount at %s failed (%v), and rollback was refused: %w", link, cause, err)
	}
	return detachMount("/proc/self/fd/"+strconv.Itoa(mountedFD), link, cause)
}

// hardenBindMountFn is the injectable entry for the hardening step: tests use
// it to simulate hardening failures and verify rollback; production never
// rewrites it.
var hardenBindMountFn = hardenBindMount

// mountSetattrFn is the injectable entry for the hardening syscall: tests use
// it to force the MS_REMOUNT fallback branch, simulating old kernels or
// seccomp policies without mount_setattr; production never rewrites it.
var mountSetattrFn = unix.MountSetattr

// remountMountFn is the injectable entry for the MS_REMOUNT fallback path:
// tests use it to inject remount errnos and to change link's path before the
// remount; production never rewrites it.
var remountMountFn = syscall.Mount

// createMountFn is the injectable mount(2) entry that establishes the bind
// mount: tests use it to inject errnos and verify the mount-failure
// classification branches; production never rewrites it.
var createMountFn = syscall.Mount

// hardenBindMount recursively sets nosuid and nodev on the freshly created
// bind mount tree.
//
// mount_setattr is preferred: one call covers the whole subtree recursively
// (kernel 5.12+) without clearing attributes such as read-only/noexec
// inherited from the source mount. When the kernel or seccomp lacks support,
// it falls back to MS_REMOUNT and explicitly replays the attributes read from
// the source mount.
func hardenBindMount(mountedFD int, link string) error {
	attr := &unix.MountAttr{Attr_set: unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NODEV}
	setattrErr := mountSetattrFn(mountedFD, "", unix.AT_EMPTY_PATH|unix.AT_RECURSIVE, attr)
	if setattrErr == nil {
		return verifyTreeHardened(mountedFD, link)
	}
	// Different kernel versions and seccomp configurations report different
	// errnos, all meaning "this call is unavailable"; any other errno is a
	// definite call failure and is reported directly.
	if !errors.Is(setattrErr, unix.ENOSYS) && !errors.Is(setattrErr, unix.EOPNOTSUPP) &&
		!errors.Is(setattrErr, unix.EINVAL) && !errors.Is(setattrErr, unix.EPERM) &&
		!errors.Is(setattrErr, unix.EACCES) {
		return fmt.Errorf("failed to harden bind mount at %s: %w", link, setattrErr)
	}

	if err := remountHardened(mountedFD, link); err != nil {
		return err
	}
	return verifyTreeHardened(mountedFD, link)
}

// remountHardened performs single-layer hardening via MS_REMOUNT on kernels
// without mount_setattr.
func remountHardened(mountedFD int, link string) error {
	if hasNested, _, err := mountTreeState(mountedFD); err == nil && hasNested {
		// MS_REMOUNT only changes the top mount; nested mounts keep their
		// original attributes. State the reason clearly here instead of letting
		// the later verification report an ambiguous "still missing
		// nosuid/nodev". Retrying will not make the kernel newer, so classify as
		// permanent to keep the caller from burning its retry budget. A missing
		// mount_setattr is a kernel-capability issue: classify as exit 5 so the
		// caller can tell it apart from permission problems.
		return fmt.Errorf("%w: %w: kernel lacks mount_setattr, cannot recursively harden the bind mount tree at %s",
			ErrBindMountUnsupported, ErrBindMountPermanentFailure, link)
	}

	flags, err := bindRemountFlagsFromFD(mountedFD, link)
	if err != nil {
		return err
	}

	// Consistent with the other hardening steps, the remount also acts on the
	// descriptor: link may be renamed or stacked on afterwards, and a
	// path-based remount would modify someone else's mount at the top of the
	// stack.
	mountPath := "/proc/self/fd/" + strconv.Itoa(mountedFD)
	err = remountMountFn("", mountPath, "", flags, "")
	if err == nil {
		return nil
	}
	// Some kernels reject the combination of MS_BIND with advisory flags
	// inherited from the source mount (the atime family, synchronous,
	// mandlock), and the accepted combinations differ across kernels; drop
	// them and try once more.
	//
	// Only advisory flags are dropped, never MS_RDONLY / MS_NOEXEC: MS_REMOUNT
	// resets the mount's flags to exactly the given set, so omitting them
	// actively clears them and a read-only volume would become writable. If
	// the kernel rejects this combination too, fall through to the
	// classification below and treat it as a permanent failure.
	if errors.Is(err, unix.EINVAL) {
		// Classify by the degraded retry's own failure: the first EINVAL only
		// says the combination with advisory flags was rejected. Classifying by
		// it would report a missing permission on retry as kernel-unsupported
		// (exit 5), and transient errors such as out-of-memory would be
		// terminalized too.
		err = remountMountFn("", mountPath, "", flags&^remountAdvisoryFlags, "")
		if err == nil {
			return nil
		}
	}
	if kind := remountErrnoSentinel(err); kind != nil {
		// The kernel rejects this flag combination, or CAP_SYS_ADMIN is missing
		// / the namespace is read-only: retrying will not change the outcome;
		// the specific sentinel decides whether the caller sees a permission
		// problem or unsupported semantics.
		return fmt.Errorf("%w: %w: failed to remount bind mount at %s with nosuid,nodev: %v",
			kind, ErrBindMountPermanentFailure, link, err)
	}
	// ENOMEM/EBUSY and the like stay unclassified and are left for the caller
	// to retry.
	return fmt.Errorf("failed to remount bind mount at %s with nosuid,nodev: %w", link, err)
}

// remountErrnoSentinel folds remount-failure errnos into specific sentinels:
// EPERM/EACCES/EROFS are capability problems (missing CAP_SYS_ADMIN, read-only
// mount namespace or filesystem); EINVAL/ENOSYS/EOPNOTSUPP mean the kernel
// does not accept these semantics. Neither changes with retries; only the
// reason the caller sees differs. Returning nil means neither class applies
// and the caller retries it as an unclassified error.
//
// Kept in one place instead of duplicated at each call site: both hardening
// and restoring inherited attributes are remounts, and separate maintenance
// would drift again into "one path classified, the other missed".
func remountErrnoSentinel(err error) error {
	switch {
	case errors.Is(err, unix.EPERM), errors.Is(err, unix.EACCES), errors.Is(err, unix.EROFS):
		return ErrBindMountPermission
	case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.EOPNOTSUPP):
		return ErrBindMountUnsupported
	}
	return nil
}

// verifyTreeHardened uses the mount-ID graph to re-check that the mount fd
// refers to and its whole subtree carry nosuid and nodev in their options.
// Looking only at the top would miss nested mounts brought in by MS_REC,
// which may still carry suid/dev.
func verifyTreeHardened(mountedFD int, link string) error {
	_, hardened, err := mountTreeState(mountedFD)
	if err != nil {
		return fmt.Errorf("failed to verify hardened bind mount tree at %s: %w", link, err)
	}
	if !hardened {
		// Not classified as permanent: attributes not yet in effect may also be
		// a transient state right after creation. Letting the caller retry as
		// an unclassified error is safer than wrongly marking it terminal.
		return fmt.Errorf("bind mount tree at %s still lacks nosuid or nodev after hardening", link)
	}
	return nil
}

// hardenRemountBaseFlags is the minimal flag set the hardening remount itself
// requires.
const hardenRemountBaseFlags = uintptr(unix.MS_REMOUNT | unix.MS_BIND | unix.MS_NOSUID | unix.MS_NODEV)

// remountAdvisoryFlags are the inherited attributes the degraded retry may
// drop. They are only hints about timestamp and persistence semantics;
// dropping them never widens access.
//
// MS_RDONLY and MS_NOEXEC are deliberately excluded: MS_REMOUNT resets the
// mount's flags to exactly the given set, so omitting them is not "keeping the
// status quo" but actively clearing them — a read-only storage volume would
// become writable and executable. If the kernel rejects even the combination
// without advisory flags, this mount fails outright.
const remountAdvisoryFlags = uintptr(unix.MS_NOATIME | unix.MS_NODIRATIME | unix.MS_RELATIME |
	unix.MS_SYNCHRONOUS | unix.MS_MANDLOCK)

// statfsToRemountFlags maps statfs attributes inherited from the source mount
// back to the flags MS_REMOUNT must replay.
//
// ST_* and MS_* use different bit layouts (ST_RELATIME is 0x1000, MS_RELATIME
// is 0x200000); testing MS_* constants against raw statfs bits would silently
// drop the atime family and misread unrelated bits. A slice rather than a
// map: flags are bitwise-or combinations, order does not matter, and tests
// can iterate the production table directly. ST_NOSUID and ST_NODEV need no
// entry: baseFlags already sets them unconditionally.
var statfsToRemountFlags = []struct {
	statfs  uintptr
	remount uintptr
}{
	{unix.ST_RDONLY, unix.MS_RDONLY},
	{unix.ST_NOEXEC, unix.MS_NOEXEC},
	{unix.ST_NOATIME, unix.MS_NOATIME},
	{unix.ST_NODIRATIME, unix.MS_NODIRATIME},
	{unix.ST_RELATIME, unix.MS_RELATIME},
	{unix.ST_SYNCHRONOUS, unix.MS_SYNCHRONOUS},
	{unix.ST_MANDLOCK, unix.MS_MANDLOCK},
}

// bindRemountFlagsFromFD reads the attributes inherited by the mount fd
// refers to and translates them into the flags MS_REMOUNT must replay.
// MS_REMOUNT keeps only explicitly passed flags; omitting one drops the
// source mount's read-only/noexec.
func bindRemountFlagsFromFD(fd int, link string) (uintptr, error) {
	var statfs unix.Statfs_t
	if err := unix.Fstatfs(fd, &statfs); err != nil {
		return 0, fmt.Errorf("failed to read bind mount flags for %s: %w", link, err)
	}

	flags := hardenRemountBaseFlags
	for _, pair := range statfsToRemountFlags {
		if uintptr(statfs.Flags)&pair.statfs != 0 { // #nosec G115 -- kernel-reported f_flags bit masks, used only for bit tests
			flags |= pair.remount
		}
	}
	// MS_NOSYMFOLLOW has no statfs counterpart (the kernel does not report it
	// via f_flags), so the source mount's attribute is lost on the remount
	// path: it only affects symlink resolution at the mount point, not the
	// hardening guarantees.
	return flags, nil
}

// inheritedAccessFlags maps statfs results to the access-control flags
// MS_REMOUNT must replay. Advisory attributes are excluded: they do not
// affect who can write or execute, and are not worth a remount for one
// replay.
func inheritedAccessFlags(statfsFlags uintptr) uintptr {
	var flags uintptr
	for _, pair := range statfsToRemountFlags {
		if pair.remount != unix.MS_RDONLY && pair.remount != unix.MS_NOEXEC {
			continue
		}
		if statfsFlags&pair.statfs != 0 {
			flags |= pair.remount
		}
	}
	return flags
}

// restoreInheritedAccessFlags gives an existing bind mount the same
// read-only/no-exec answers as its source.
//
// The hardening remount resets the mount's per-mount flags to exactly the
// given set, so a mount that lost inherited attributes on the degraded path
// still reads as "hardened" — mountTreeState only checks nosuid and nodev,
// which are exactly the two hardening sets itself. Short-circuiting on that
// verdict would keep publishing a writable view of a read-only volume on
// every replay, and no later step would ever notice.
//
// Both sides are read via fstatfs. On kernels that compute per-mount flags
// (5.12+) the readings are accurate; on older kernels both sides only have
// superblock flags, the comparison naturally matches, and this gap stays as
// is instead of turning into a remount on every replay.
func restoreInheritedAccessFlags(target string, mountedFD int, link string) error {
	targetFD, err := unix.Open(target, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("failed to open bind mount source %s: %w", target, err)
	}
	defer func() { _ = unix.Close(targetFD) }()

	var targetStatfs, mountedStatfs unix.Statfs_t
	if err := unix.Fstatfs(targetFD, &targetStatfs); err != nil {
		if errors.Is(err, unix.EBADF) {
			// fstatfs on an O_PATH fd requires Linux 3.12+. Older kernels do
			// not report per-mount attributes either; both readings match and
			// the gap stays as is.
			return nil
		}
		return fmt.Errorf("failed to read the source mount attributes for %s: %w", link, err)
	}
	if err := unix.Fstatfs(mountedFD, &mountedStatfs); err != nil {
		if errors.Is(err, unix.EBADF) {
			return nil
		}
		return fmt.Errorf("failed to read the bind mount attributes for %s: %w", link, err)
	}

	want := inheritedAccessFlags(uintptr(targetStatfs.Flags))       // #nosec G115 -- kernel-reported f_flags bit masks
	if inheritedAccessFlags(uintptr(mountedStatfs.Flags)) == want { // #nosec G115 -- kernel-reported f_flags bit masks
		return nil
	}

	// Neither direction is tolerated: missing the source's ro/noexec widens
	// access, and adding what the source lacks narrows to a state the caller
	// never asked for. Rewrite directly to the source's set.
	flags, err := bindRemountFlagsFromFD(mountedFD, link)
	if err != nil {
		return err
	}
	flags = flags&^(unix.MS_RDONLY|unix.MS_NOEXEC) | want
	// Consistent with hardening, the remount acts on the descriptor: a
	// path-based remount would modify someone else's mount at the top of the
	// stack after link has been renamed or stacked on.
	if err := remountMountFn("", "/proc/self/fd/"+strconv.Itoa(mountedFD), "", flags, ""); err != nil {
		if kind := remountErrnoSentinel(err); kind != nil {
			// EINVAL/ENOSYS/EOPNOTSUPP mean the kernel rejects these attributes;
			// EPERM/EACCES/EROFS mean missing capability or a read-only
			// namespace. Neither depends on the retry count; the specific
			// sentinel decides which one the caller sees. Without this tier,
			// this doomed attach would return as an unclassified error and be
			// retried with backoff until the budget is exhausted.
			return fmt.Errorf("%w: %w: failed to restore the inherited attributes of bind mount %s: %v",
				kind, ErrBindMountPermanentFailure, link, err)
		}
		return fmt.Errorf("failed to restore the inherited attributes of bind mount %s: %w", link, err)
	}
	return nil
}
