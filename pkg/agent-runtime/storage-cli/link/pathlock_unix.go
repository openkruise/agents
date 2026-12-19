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
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// defaultPathLockRoot is root-owned and not writable by sandbox workloads,
// unlike /tmp (mode 1777), where any process could squat the predictable
// per-UID directory name and silently disable or block cross-process locking.
const defaultPathLockRoot = "/run"

// pathLockRootOverrideEnv selects a shared root across mount namespaces. Every
// cooperating process must use the same stable path to preserve mutual exclusion.
const pathLockRootOverrideEnv = "SANDBOX_STORAGE_LOCK_ROOT"

// pathLockRequiredEnv enables strict locking for true/1/yes/on, ignoring case
// and whitespace. Otherwise, infrastructure failures warn and continue for
// compatibility; deployments requiring concurrency guarantees must enable it.
const pathLockRequiredEnv = "SANDBOX_STORAGE_LOCK_REQUIRED"

// pathLockRoot is initialized from the environment; tests may isolate it.
var pathLockRoot = defaultPathLockRoot

func init() {
	pathLockRoot = resolvePathLockRoot(os.Getenv(pathLockRootOverrideEnv))
}

// resolvePathLockRoot applies a non-empty environment override.
func resolvePathLockRoot(envValue string) string {
	if override := strings.TrimSpace(envValue); override != "" {
		return override
	}
	return defaultPathLockRoot
}

type pathLock struct {
	file *os.File
}

// acquirePathLockBestEffort acquires an exclusive lock before idempotency checks.
// Infrastructure failures return a nil lock with a warning unless strict mode
// is enabled. All creation paths use this wrapper to preserve compatibility.
func acquirePathLockBestEffort(link string) (*pathLock, error) {
	lock, err := acquirePathLock(link)
	if err != nil {
		if pathLockStrictMode() {
			return nil, err
		}
		log.Printf("Warning: failed to acquire path lock for link %s, continuing without cross-process lock: %s", sanitizeLogValue(link), sanitizeLogValue(err.Error()))
		return nil, nil
	}
	return lock, nil
}

// acquirePathLock serializes cooperating processes using a normalized path key.
func acquirePathLock(link string) (*pathLock, error) {
	normalizedLink, err := normalizeLinkPath(link)
	if err != nil {
		return nil, err
	}

	dirFD, lockDir, err := openPathLockDirectory()
	if err != nil {
		return nil, err
	}

	lockName := pathLockFileName(normalizedLink)
	lockPath := filepath.Join(lockDir, lockName)
	// lockDir and lockName are derived from guarded inputs, but keep the final
	// artifact sink-side guard so a parent escape can never reach the lock file.
	if strings.Contains(lockPath, "..") {
		return nil, errors.Join(
			fmt.Errorf("path lock path must not contain ..: %s", lockPath),
			closeFD(dirFD, "path lock directory"),
		)
	}
	lockFD, openErr := unix.Openat(dirFD, lockName,
		unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	closeDirErr := closeFD(dirFD, "path lock directory")
	if openErr != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to open path lock file %s: %w", lockPath, openErr),
			closeDirErr,
		)
	}
	if closeDirErr != nil {
		return nil, errors.Join(closeDirErr, closeFD(lockFD, "path lock file"))
	}

	if err := validatePathLockFile(lockFD, lockPath); err != nil {
		return nil, errors.Join(err, closeFD(lockFD, "path lock file"))
	}

	// Explicitly retain close-on-exec across the Go file wrapper's lifecycle.
	if _, err := unix.FcntlInt(uintptr(lockFD), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
		return nil, errors.Join(fmt.Errorf("failed to secure path lock descriptor: %w", err), closeFD(lockFD, "path lock file"))
	}

	file := os.NewFile(uintptr(lockFD), lockPath)
	if file == nil {
		return nil, errors.Join(
			fmt.Errorf("failed to create file object for path lock %s", lockPath),
			closeFD(lockFD, "path lock file"),
		)
	}

	for {
		err = unix.Flock(lockFD, unix.LOCK_EX)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to acquire path lock %s: %w", lockPath, err),
			closeFile(file, "path lock file"),
		)
	}

	// Refresh after acquisition, including after a long wait. Age-based cleanup
	// must exclude this directory while operations may hold locks for long periods.
	if err := touchPathLockFile(lockFD, lockPath); err != nil {
		log.Printf("Warning: %v", sanitizeLogValue(err.Error()))
	}
	return &pathLock{file: file}, nil
}

// releasePathLock joins unlock/close failures into the result in strict mode.
// Best-effort mode warns without changing the completed operation's result.
// Lock files remain in place: unlinking would split contenders across inodes.
func releasePathLock(retErr *error, lock *pathLock) {
	if lock == nil || lock.file == nil {
		return
	}

	var releaseErr error
	if err := unix.Flock(int(lock.file.Fd()), unix.LOCK_UN); err != nil {
		releaseErr = errors.Join(releaseErr, fmt.Errorf("failed to unlock path lock: %w", err))
	}
	if err := lock.file.Close(); err != nil {
		releaseErr = errors.Join(releaseErr, fmt.Errorf("failed to close path lock file: %w", err))
	}
	if releaseErr == nil {
		return
	}
	if pathLockStrictMode() {
		*retErr = errors.Join(*retErr, releaseErr)
		return
	}
	log.Printf("Warning: %v", sanitizeLogValue(releaseErr.Error()))
}

// pathLockStrictMode reports whether locking failures must fail the operation.
func pathLockStrictMode() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(pathLockRequiredEnv))) {
	case "true", "1", "yes", "on":
		return true
	default:
		return false
	}
}

func pathLockDirectory() string {
	return filepath.Join(pathLockRoot, ".storage-cli-link-locks-"+strconv.Itoa(os.Geteuid()))
}

func openPathLockDirectory() (int, string, error) {
	lockDir := pathLockDirectory()
	// The lock root may come from an operator-supplied environment override;
	// refuse parent escapes before any path-based call below.
	if strings.Contains(lockDir, "..") {
		return -1, lockDir, fmt.Errorf("path lock directory must not contain ..: %s", lockDir)
	}
	if err := os.Mkdir(lockDir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return -1, lockDir, fmt.Errorf("failed to create path lock directory %s: %w", lockDir, err)
	}

	info, err := os.Lstat(lockDir)
	if err != nil {
		return -1, lockDir, fmt.Errorf("failed to inspect path lock directory %s: %w", lockDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return -1, lockDir, fmt.Errorf("path lock directory must not be a symlink: %s", lockDir)
	}

	dirFD, err := unix.Open(lockDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, lockDir, fmt.Errorf("failed to open path lock directory %s: %w", lockDir, err)
	}

	var stat unix.Stat_t
	if err := unix.Fstat(dirFD, &stat); err != nil {
		return -1, lockDir, errors.Join(
			fmt.Errorf("failed to stat path lock directory %s: %w", lockDir, err),
			closeFD(dirFD, "path lock directory"),
		)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return -1, lockDir, errors.Join(
			fmt.Errorf("path lock directory is not a directory: %s", lockDir),
			closeFD(dirFD, "path lock directory"),
		)
	}
	if int(stat.Uid) != os.Geteuid() {
		return -1, lockDir, errors.Join(
			fmt.Errorf("path lock directory %s is owned by uid %d, expected %d", lockDir, stat.Uid, os.Geteuid()),
			closeFD(dirFD, "path lock directory"),
		)
	}
	if stat.Mode&0777 != 0700 {
		return -1, lockDir, errors.Join(
			fmt.Errorf("path lock directory %s has permissions %04o, expected 0700", lockDir, stat.Mode&0777),
			closeFD(dirFD, "path lock directory"),
		)
	}

	return dirFD, lockDir, nil
}

func validatePathLockFile(fd int, path string) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return fmt.Errorf("failed to stat path lock file %s: %w", path, err)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("path lock file is not a regular file: %s", path)
	}
	if int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("path lock file %s is owned by uid %d, expected %d", path, stat.Uid, os.Geteuid())
	}
	if err := unix.Fchmod(fd, 0600); err != nil {
		return fmt.Errorf("failed to secure path lock file %s: %w", path, err)
	}
	return nil
}

func pathLockFileName(normalizedLink string) string {
	key := sha256.Sum256([]byte(normalizedLink))
	return fmt.Sprintf("%x.lock", key)
}

// touchPathLockFile refreshes atime/mtime because flock does not update them.
// Removing an active lock file allows new contenders to lock a different inode,
// so age-based cleaners must not remove this namespace while it is in use.
func touchPathLockFile(fd int, path string) error {
	now := unix.NsecToTimeval(time.Now().UnixNano())
	if err := unix.Futimes(fd, []unix.Timeval{now, now}); err != nil {
		return fmt.Errorf("failed to refresh timestamp of path lock file %s: %w", path, err)
	}
	return nil
}

func closeFD(fd int, name string) error {
	if err := unix.Close(fd); err != nil {
		return fmt.Errorf("failed to close %s: %w", name, err)
	}
	return nil
}

func closeFile(file *os.File, name string) error {
	if err := file.Close(); err != nil {
		return fmt.Errorf("failed to close %s: %w", name, err)
	}
	return nil
}
