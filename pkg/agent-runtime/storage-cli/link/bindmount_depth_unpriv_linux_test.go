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

	"golang.org/x/sys/unix"
)

// The tests in this file deliberately require no privileges: they exercise the
// decision branches of the bind-mount implementation with ordinary
// directories, fixture mount tables, and injected syscall hooks, so the
// coverage they produce also applies on unprivileged CI runners where the
// mount(2)-based tests are skipped.

// openDirFDForTest opens path as a directory descriptor for fd-based helpers.
func openDirFDForTest(t *testing.T, path string) int {
	t.Helper()
	fd, err := unix.Open(path, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Failed to open %s as directory fd: %v", path, err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return fd
}

// openLeafMountFDForTest opens a directory fd on a mount that has no nested
// mounts. The remount-fallback branches of hardening short-circuit with the
// "kernel lacks mount_setattr" sentinel when nested mounts exist, which is
// environment-dependent; /dev/shm is a leaf tmpfs on CI runners and in
// containers, so tests that must reach the remount use it and skip elsewhere.
func openLeafMountFDForTest(t *testing.T) int {
	t.Helper()
	fd := openDirFDForTest(t, "/dev/shm")
	hasNested, _, err := mountTreeState(fd)
	if err != nil {
		t.Fatalf("Expected /dev/shm mount state to resolve: %v", err)
	}
	if hasNested {
		t.Skip("Skipping: /dev/shm has nested mounts in this environment")
	}
	return fd
}

func TestMountIDFromFDOnOrdinaryDirectory(t *testing.T) {
	fd := openDirFDForTest(t, t.TempDir())
	id, err := mountIDFromFD(fd)
	if err != nil {
		t.Fatalf("Expected the mount ID of an ordinary directory to resolve, got: %v", err)
	}
	if id == 0 {
		t.Fatal("Expected a non-zero mount ID")
	}
}

func TestMountIDFromFDInvalidDescriptor(t *testing.T) {
	if _, err := mountIDFromFD(-1); err == nil {
		t.Fatal("Expected an invalid descriptor to fail")
	}
}

func TestMountTreeStateOnOrdinaryDirectory(t *testing.T) {
	// Every live descriptor belongs to a mount that mountinfo must list, so the
	// entry must be resolvable. The (hasNested, hardened) verdict is
	// environment-dependent and is asserted elsewhere against fixture tables.
	fd := openDirFDForTest(t, t.TempDir())
	if _, _, err := mountTreeState(fd); err != nil {
		t.Fatalf("Expected the mount table to cover an ordinary directory, got: %v", err)
	}
}

func TestVerifyPinnedMountDecision(t *testing.T) {
	t.Run("same mount stays consistent", func(t *testing.T) {
		dir := t.TempDir()
		mountedFD := openDirFDForTest(t, dir)
		if err := verifyPinnedMount(mountedFD, dir); err != nil {
			t.Fatalf("Expected the still-current mount to verify, got: %v", err)
		}
	})

	t.Run("foreign mount on link is refused", func(t *testing.T) {
		// /proc lives on its own mount, so its mount ID necessarily differs from
		// the ordinary directory fd's.
		mountedFD := openDirFDForTest(t, t.TempDir())
		err := verifyPinnedMount(mountedFD, "/proc")
		if err == nil {
			t.Fatal("Expected a stacked foreign mount to be refused")
		}
		if !strings.Contains(err.Error(), "stacked a mount") {
			t.Fatalf("Expected the refusal to name the stacking risk, got: %v", err)
		}
	})

	t.Run("unresolvable descriptor degrades to consistent", func(t *testing.T) {
		if err := verifyPinnedMount(-1, filepath.Join(t.TempDir(), "link")); err != nil {
			t.Fatalf("Expected an unresolvable mount ID to keep the removal safe, got: %v", err)
		}
	})
}

func TestValidateBindMountedFD(t *testing.T) {
	t.Run("same target stays consistent", func(t *testing.T) {
		dir := t.TempDir()
		fd := openDirFDForTest(t, dir)
		if err := validateBindMountedFD(dir, filepath.Join(dir, "link"), fd); err != nil {
			t.Fatalf("Expected a matching descriptor to validate, got: %v", err)
		}
	})

	t.Run("descriptor from another directory is refused", func(t *testing.T) {
		target := t.TempDir()
		wrongFD := openDirFDForTest(t, t.TempDir())
		err := validateBindMountedFD(target, filepath.Join(target, "link"), wrongFD)
		if !errors.Is(err, ErrBindMountInvalidPath) || !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Fatalf("Expected the invalid-path permanence classification, got: %v", err)
		}
		if !strings.Contains(err.Error(), "does not refer to target") {
			t.Fatalf("Expected the mismatch to be named, got: %v", err)
		}
	})

	t.Run("invalid descriptor fails the stat", func(t *testing.T) {
		err := validateBindMountedFD(t.TempDir(), "link", -1)
		if err == nil || !strings.Contains(err.Error(), "failed to stat mounted bind point fd") {
			t.Fatalf("Expected the mounted-descriptor stat failure, got: %v", err)
		}
	})

	t.Run("missing target fails the reopen", func(t *testing.T) {
		fd := openDirFDForTest(t, t.TempDir())
		err := validateBindMountedFD(filepath.Join(t.TempDir(), "missing"), "link", fd)
		if err == nil || !strings.Contains(err.Error(), "failed to reopen bind mount target") {
			t.Fatalf("Expected the target reopen failure, got: %v", err)
		}
	})
}

func TestDetachMountReportsRollbackFailure(t *testing.T) {
	cause := errors.New("original mount failure")
	err := detachMount(filepath.Join(t.TempDir(), "not-a-mount"), "some-link", cause)
	if err == nil {
		t.Fatal("Expected the unmount of an ordinary path to fail")
	}
	if !strings.Contains(err.Error(), "rollback also failed") {
		t.Fatalf("Expected the rollback failure to be joined, got: %v", err)
	}
	if !strings.Contains(err.Error(), "original mount failure") {
		t.Fatalf("Expected the original cause to stay visible, got: %v", err)
	}
}

func TestRollbackBindMountRefusesForeignMount(t *testing.T) {
	// The descriptor belongs to an ordinary directory while link carries the
	// proc mount, so verification must refuse the teardown.
	fd := openDirFDForTest(t, t.TempDir())
	err := rollbackBindMount(fd, "/proc", errors.New("hardening failed"))
	if err == nil {
		t.Fatal("Expected the rollback to refuse a foreign mount")
	}
	if !strings.Contains(err.Error(), "rollback was refused") {
		t.Fatalf("Expected the refusal wording, got: %v", err)
	}
	if !strings.Contains(err.Error(), "hardening failed") {
		t.Fatalf("Expected the original cause to stay visible, got: %v", err)
	}
}

func TestMountPointOccupantAgainstProcMountinfo(t *testing.T) {
	occupant := mountPointOccupant("/")
	if occupant == "" {
		t.Fatal("Expected the root mount to have an occupant description")
	}
	if !strings.Contains(occupant, "mount ID ") {
		t.Fatalf("Expected the description to name the mount ID, got: %q", occupant)
	}

	if occupant := mountPointOccupant(filepath.Join(t.TempDir(), "never-mounted")); occupant != "" {
		t.Fatalf("Expected no occupant for an ordinary path, got: %q", occupant)
	}
}

func TestIsMountPointWithProcMountinfo(t *testing.T) {
	mounted, err := isMountPoint("/")
	if err != nil {
		t.Fatalf("Expected the root mount check to succeed, got: %v", err)
	}
	if !mounted {
		t.Fatal("Expected / to be a mount point")
	}

	mounted, err = isMountPoint(filepath.Join(t.TempDir(), "never-mounted"))
	if err != nil {
		t.Fatalf("Expected the ordinary path check to succeed, got: %v", err)
	}
	if mounted {
		t.Fatal("Expected an ordinary path not to be a mount point")
	}
}

func TestInheritedAccessFlags(t *testing.T) {
	tests := []struct {
		name       string
		statfs     uintptr
		wantAccess uintptr
	}{
		{name: "nothing inherited", statfs: 0, wantAccess: 0},
		{name: "read-only", statfs: unix.ST_RDONLY, wantAccess: unix.MS_RDONLY},
		{name: "no-exec", statfs: unix.ST_NOEXEC, wantAccess: unix.MS_NOEXEC},
		{name: "read-only and no-exec", statfs: unix.ST_RDONLY | unix.ST_NOEXEC, wantAccess: unix.MS_RDONLY | unix.MS_NOEXEC},
		{name: "advisory attributes are dropped", statfs: unix.ST_RDONLY | unix.ST_NOATIME | unix.ST_RELATIME, wantAccess: unix.MS_RDONLY},
		{name: "all bits", statfs: ^uintptr(0), wantAccess: unix.MS_RDONLY | unix.MS_NOEXEC},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := inheritedAccessFlags(tt.statfs); got != tt.wantAccess {
				t.Fatalf("inheritedAccessFlags(%#x) = %#x, want %#x", tt.statfs, got, tt.wantAccess)
			}
		})
	}
}

func TestBindRemountFlagsFromFD(t *testing.T) {
	fd := openDirFDForTest(t, t.TempDir())
	flags, err := bindRemountFlagsFromFD(fd, "link")
	if err != nil {
		t.Fatalf("Expected the remount flags of a live descriptor to resolve, got: %v", err)
	}
	if flags&hardenRemountBaseFlags != hardenRemountBaseFlags {
		t.Fatalf("Expected the hardening base flags to be set, got: %#x", flags)
	}

	if _, err := bindRemountFlagsFromFD(-1, "link"); err == nil ||
		!strings.Contains(err.Error(), "failed to read bind mount flags") {
		t.Fatalf("Expected an invalid descriptor to fail, got: %v", err)
	}
}

func TestRestoreInheritedAccessFlags(t *testing.T) {
	t.Run("missing source fails the open", func(t *testing.T) {
		err := restoreInheritedAccessFlags(filepath.Join(t.TempDir(), "missing"), -1, "link")
		if err == nil || !strings.Contains(err.Error(), "failed to open bind mount source") {
			t.Fatalf("Expected the source open failure, got: %v", err)
		}
	})

	t.Run("matching attributes are left alone", func(t *testing.T) {
		dir := t.TempDir()
		fd := openDirFDForTest(t, dir)
		if err := restoreInheritedAccessFlags(dir, fd, filepath.Join(dir, "link")); err != nil {
			t.Fatalf("Expected matching attributes to need no remount, got: %v", err)
		}
	})

	t.Run("unreadable descriptor degrades like an old kernel", func(t *testing.T) {
		// fstatfs on an invalid descriptor reports EBADF, the same shape old
		// kernels produce for O_PATH descriptors; the contract is to keep the
		// gap as is instead of failing.
		if err := restoreInheritedAccessFlags(t.TempDir(), -1, "link"); err != nil {
			t.Fatalf("Expected the EBADF reading to degrade silently, got: %v", err)
		}
	})
}

// injectHardenStepsForTest installs the given hardening syscall implementations
// and restores the production ones afterwards.
func injectHardenStepsForTest(t *testing.T,
	setattr func(int, string, uint, *unix.MountAttr) error,
	remount func(string, string, string, uintptr, string) error) {
	t.Helper()
	originalSetattr := mountSetattrFn
	originalRemount := remountMountFn
	mountSetattrFn = setattr
	remountMountFn = remount
	t.Cleanup(func() {
		mountSetattrFn = originalSetattr
		remountMountFn = originalRemount
	})
}

func TestHardenBindMountClassifications(t *testing.T) {
	t.Run("setattr failure outside the fallback list is direct", func(t *testing.T) {
		dir := t.TempDir()
		fd := openDirFDForTest(t, dir)
		remountCalled := false
		injectHardenStepsForTest(t,
			func(int, string, uint, *unix.MountAttr) error { return unix.EIO },
			func(string, string, string, uintptr, string) error {
				remountCalled = true
				return nil
			})

		err := hardenBindMount(fd, filepath.Join(dir, "link"))
		if err == nil || !strings.Contains(err.Error(), "failed to harden bind mount") {
			t.Fatalf("Expected the direct setattr failure, got: %v", err)
		}
		if remountCalled {
			t.Fatal("Expected no remount fallback for a direct setattr failure")
		}
	})

	t.Run("remount fallback permission failure carries the sentinel", func(t *testing.T) {
		dir := t.TempDir()
		fd := openLeafMountFDForTest(t)
		var lastFlags uintptr
		injectHardenStepsForTest(t,
			func(int, string, uint, *unix.MountAttr) error { return unix.ENOSYS },
			func(source, target, fstype string, flags uintptr, data string) error {
				lastFlags = flags
				return unix.EPERM
			})

		err := hardenBindMount(fd, filepath.Join(dir, "link"))
		if !errors.Is(err, ErrBindMountPermission) || !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Fatalf("Expected the permission classification, got: %v", err)
		}
		if lastFlags&hardenRemountBaseFlags != hardenRemountBaseFlags {
			t.Fatalf("Expected the remount to carry the hardening flags, got: %#x", lastFlags)
		}
	})

	t.Run("remount fallback rejected twice carries the unsupported sentinel", func(t *testing.T) {
		dir := t.TempDir()
		fd := openLeafMountFDForTest(t)
		injectHardenStepsForTest(t,
			func(int, string, uint, *unix.MountAttr) error { return unix.ENOSYS },
			func(string, string, string, uintptr, string) error { return unix.EINVAL })

		err := hardenBindMount(fd, filepath.Join(dir, "link"))
		if !errors.Is(err, ErrBindMountUnsupported) || !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Fatalf("Expected the unsupported classification, got: %v", err)
		}
	})

	t.Run("remount fallback with transient errno stays unclassified", func(t *testing.T) {
		dir := t.TempDir()
		fd := openLeafMountFDForTest(t)
		injectHardenStepsForTest(t,
			func(int, string, uint, *unix.MountAttr) error { return unix.ENOSYS },
			func(string, string, string, uintptr, string) error { return unix.ENOMEM })

		err := hardenBindMount(fd, filepath.Join(dir, "link"))
		if errors.Is(err, ErrBindMountPermanentFailure) {
			t.Fatalf("Expected a retryable unclassified failure, got: %v", err)
		}
		if err == nil || !strings.Contains(err.Error(), "failed to remount bind mount") {
			t.Fatalf("Expected the remount failure wording, got: %v", err)
		}
	})

	t.Run("advisory-flag retry keeps the minimal set", func(t *testing.T) {
		dir := t.TempDir()
		fd := openLeafMountFDForTest(t)
		var retryFlags uintptr
		calls := 0
		injectHardenStepsForTest(t,
			func(int, string, uint, *unix.MountAttr) error { return unix.ENOSYS },
			func(source, target, fstype string, flags uintptr, data string) error {
				calls++
				if calls == 1 {
					return unix.EINVAL
				}
				retryFlags = flags
				return nil
			})

		err := hardenBindMount(fd, filepath.Join(dir, "link"))
		// After the retried remount succeeds the real tree verification runs on
		// the unprivileged directory; depending on the environment it either
		// reports the missing attributes or passes.
		if err == nil {
			return
		}
		if !strings.Contains(err.Error(), "still lacks nosuid or nodev") &&
			!strings.Contains(err.Error(), "failed to verify hardened bind mount tree") {
			t.Fatalf("Unexpected hardening result: %v", err)
		}
		if calls != 2 {
			t.Fatalf("Expected exactly one retry, got %d calls", calls)
		}
		if retryFlags&remountAdvisoryFlags != 0 {
			t.Fatalf("Expected the retry to drop advisory flags, got: %#x", retryFlags)
		}
		if retryFlags&hardenRemountBaseFlags != hardenRemountBaseFlags {
			t.Fatalf("Expected the retry to keep the hardening flags, got: %#x", retryFlags)
		}
	})

	t.Run("successful setattr still verifies the real tree", func(t *testing.T) {
		dir := t.TempDir()
		fd := openDirFDForTest(t, dir)
		injectHardenStepsForTest(t,
			func(int, string, uint, *unix.MountAttr) error { return nil },
			func(string, string, string, uintptr, string) error { return unix.EPERM })

		err := hardenBindMount(fd, filepath.Join(dir, "link"))
		if err == nil {
			return
		}
		if !strings.Contains(err.Error(), "still lacks nosuid or nodev") &&
			!strings.Contains(err.Error(), "failed to verify hardened bind mount tree") {
			t.Fatalf("Unexpected hardening result: %v", err)
		}
	})
}

func TestVerifyTreeHardenedOnOrdinaryDirectory(t *testing.T) {
	fd := openDirFDForTest(t, t.TempDir())
	err := verifyTreeHardened(fd, "link")
	if err == nil {
		return
	}
	if !strings.Contains(err.Error(), "still lacks nosuid or nodev") &&
		!strings.Contains(err.Error(), "failed to verify hardened bind mount tree") {
		t.Fatalf("Unexpected verification result: %v", err)
	}
}

func TestNormalizeBindMountTarget(t *testing.T) {
	t.Run("empty target is refused", func(t *testing.T) {
		_, err := normalizeBindMountTarget("")
		if !errors.Is(err, ErrBindMountInvalidPath) || !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Fatalf("Expected the invalid-path classification, got: %v", err)
		}
		if !strings.Contains(err.Error(), "target path cannot be empty") {
			t.Fatalf("Expected the empty-path wording, got: %v", err)
		}
	})

	t.Run("whitespace-only target is refused", func(t *testing.T) {
		if _, err := normalizeBindMountTarget("  \t "); err == nil ||
			!strings.Contains(err.Error(), "target path cannot be empty") {
			t.Fatalf("Expected the whitespace target to be refused, got: %v", err)
		}
	})

	t.Run("relative target becomes absolute", func(t *testing.T) {
		normalized, err := normalizeBindMountTarget(filepath.Join(t.TempDir(), "..", "target"))
		if err != nil {
			t.Fatalf("Expected normalization to succeed, got: %v", err)
		}
		if !filepath.IsAbs(normalized) {
			t.Fatalf("Expected an absolute path, got: %q", normalized)
		}
	})
}

func TestValidateBindMountTarget(t *testing.T) {
	t.Run("missing target is not ready", func(t *testing.T) {
		err := validateBindMountTarget(filepath.Join(t.TempDir(), "missing"))
		if !errors.Is(err, ErrBindMountTargetNotReady) {
			t.Fatalf("Expected the target-not-ready classification, got: %v", err)
		}
	})

	t.Run("symlink target is refused", func(t *testing.T) {
		dir := t.TempDir()
		symlink := filepath.Join(dir, "symlink")
		if err := os.Symlink(dir, symlink); err != nil {
			t.Fatalf("Failed to create the symlink: %v", err)
		}
		err := validateBindMountTarget(symlink)
		if !errors.Is(err, ErrBindMountInvalidPath) || !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Fatalf("Expected the invalid-path classification, got: %v", err)
		}
	})

	t.Run("regular file target is refused", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
			t.Fatalf("Failed to create the file: %v", err)
		}
		err := validateBindMountTarget(path)
		if !errors.Is(err, ErrBindMountInvalidPath) {
			t.Fatalf("Expected the invalid-path classification, got: %v", err)
		}
		if !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("Expected the non-directory wording, got: %v", err)
		}
	})

	t.Run("ordinary directory is not ready", func(t *testing.T) {
		err := validateBindMountTarget(t.TempDir())
		if !errors.Is(err, ErrBindMountTargetNotReady) {
			t.Fatalf("Expected the target-not-ready classification, got: %v", err)
		}
		if !strings.Contains(err.Error(), "not a mount point") {
			t.Fatalf("Expected the mount-point wording, got: %v", err)
		}
	})

	t.Run("unreadable mount table is not ready", func(t *testing.T) {
		tmp := t.TempDir()
		original := mountInfoPath
		mountInfoPath = filepath.Join(tmp, "definitely-missing")
		t.Cleanup(func() { mountInfoPath = original })

		err := validateBindMountTarget(tmp)
		if !errors.Is(err, ErrBindMountTargetNotReady) {
			t.Fatalf("Expected the target-not-ready classification, got: %v", err)
		}
		if !strings.Contains(err.Error(), "failed to check whether") {
			t.Fatalf("Expected the mount-table failure wording, got: %v", err)
		}
	})

	t.Run("parent escape is refused", func(t *testing.T) {
		err := validateBindMountTarget(t.TempDir() + string(filepath.Separator) + "..")
		if !errors.Is(err, ErrBindMountInvalidPath) || !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Fatalf("Expected the invalid-path classification, got: %v", err)
		}
		if !strings.Contains(err.Error(), "must not contain ..") {
			t.Fatalf("Expected the parent-escape wording, got: %v", err)
		}
	})
}

func TestIsBindMounted(t *testing.T) {
	t.Run("missing link is not mounted", func(t *testing.T) {
		mounted, err := isBindMounted(t.TempDir(), filepath.Join(t.TempDir(), "missing"))
		if err != nil || mounted {
			t.Fatalf("Expected a missing link to be unmounted (%v, %v)", mounted, err)
		}
	})

	t.Run("symlink link is not mounted", func(t *testing.T) {
		dir := t.TempDir()
		symlink := filepath.Join(dir, "symlink")
		if err := os.Symlink(dir, symlink); err != nil {
			t.Fatalf("Failed to create the symlink: %v", err)
		}
		mounted, err := isBindMounted(dir, symlink)
		if err != nil || mounted {
			t.Fatalf("Expected a symlink link to be unmounted (%v, %v)", mounted, err)
		}
	})

	t.Run("different inodes are not mounted", func(t *testing.T) {
		mounted, err := isBindMounted(t.TempDir(), t.TempDir())
		if err != nil || mounted {
			t.Fatalf("Expected different directories to be unmounted (%v, %v)", mounted, err)
		}
	})

	t.Run("missing target fails the stat", func(t *testing.T) {
		_, err := isBindMounted(filepath.Join(t.TempDir(), "missing"), t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "failed to stat target") {
			t.Fatalf("Expected the target stat failure, got: %v", err)
		}
	})

	t.Run("shared inode counts as mounted", func(t *testing.T) {
		dir := t.TempDir()
		mounted, err := isBindMounted(dir, dir)
		if err != nil {
			t.Fatalf("Expected the shared inode to be readable, got: %v", err)
		}
		if !mounted {
			t.Fatal("Expected a shared-inode link to count as mounted")
		}
	})

	t.Run("parent escape in target is refused", func(t *testing.T) {
		_, err := isBindMounted(t.TempDir()+string(filepath.Separator)+"..", t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "target path must not contain ..") {
			t.Fatalf("Expected the target parent-escape refusal, got: %v", err)
		}
	})

	t.Run("parent escape in link is refused", func(t *testing.T) {
		_, err := isBindMounted(t.TempDir(), t.TempDir()+string(filepath.Separator)+"..")
		if err == nil || !strings.Contains(err.Error(), "link path must not contain ..") {
			t.Fatalf("Expected the link parent-escape refusal, got: %v", err)
		}
	})
}

func TestValidateExistingMountTarget(t *testing.T) {
	t.Run("matching target stays consistent", func(t *testing.T) {
		dir := t.TempDir()
		fd := openDirFDForTest(t, dir)
		if err := validateExistingMountTarget(dir, filepath.Join(dir, "link"), fd); err != nil {
			t.Fatalf("Expected a matching descriptor to validate, got: %v", err)
		}
	})

	t.Run("renamed target is reported", func(t *testing.T) {
		other := t.TempDir()
		fd := openDirFDForTest(t, t.TempDir())
		err := validateExistingMountTarget(other, filepath.Join(other, "link"), fd)
		if err == nil || !strings.Contains(err.Error(), "no longer refers to target") {
			t.Fatalf("Expected the rename report, got: %v", err)
		}
	})

	t.Run("missing target fails the open", func(t *testing.T) {
		fd := openDirFDForTest(t, t.TempDir())
		err := validateExistingMountTarget(filepath.Join(t.TempDir(), "missing"), "link", fd)
		if err == nil || !strings.Contains(err.Error(), "failed to open bind mount target") {
			t.Fatalf("Expected the target open failure, got: %v", err)
		}
	})

	t.Run("invalid descriptor fails the stat", func(t *testing.T) {
		err := validateExistingMountTarget(t.TempDir(), "link", -1)
		if err == nil || !strings.Contains(err.Error(), "failed to stat existing bind mount point") {
			t.Fatalf("Expected the descriptor stat failure, got: %v", err)
		}
	})
}

func TestValidateExistingMountPointDecision(t *testing.T) {
	t.Run("ordinary directory is not a mount point", func(t *testing.T) {
		dir := t.TempDir()
		fd := openDirFDForTest(t, dir)
		err := validateExistingMountPoint(filepath.Join(dir, "link"), fd)
		if err == nil || !strings.Contains(err.Error(), "is not a mount point") {
			t.Fatalf("Expected the ordinary directory to be refused, got: %v", err)
		}
	})

	t.Run("invalid descriptor fails the mount ID read", func(t *testing.T) {
		err := validateExistingMountPoint("link", -1)
		if err == nil || !strings.Contains(err.Error(), "failed to read the mount ID") {
			t.Fatalf("Expected the mount ID read failure, got: %v", err)
		}
	})

	t.Run("missing parent fails the open", func(t *testing.T) {
		fd := openDirFDForTest(t, t.TempDir())
		err := validateExistingMountPoint(filepath.Join(t.TempDir(), "missing", "link"), fd)
		if err == nil || !strings.Contains(err.Error(), "failed to open the parent directory") {
			t.Fatalf("Expected the parent open failure, got: %v", err)
		}
	})
}

func TestEnsureExistingBindMountHardened(t *testing.T) {
	t.Run("missing link fails the open", func(t *testing.T) {
		err := ensureExistingBindMountHardened(t.TempDir(), filepath.Join(t.TempDir(), "missing"))
		if err == nil || !strings.Contains(err.Error(), "failed to open existing bind mount point") {
			t.Fatalf("Expected the link open failure, got: %v", err)
		}
	})

	t.Run("ordinary directory is refused as not a mount", func(t *testing.T) {
		dir := t.TempDir()
		err := ensureExistingBindMountHardened(dir, dir)
		if err == nil || !strings.Contains(err.Error(), "is not a mount point") {
			t.Fatalf("Expected the ordinary-directory refusal, got: %v", err)
		}
	})
}

func TestOpenBindMountPoint(t *testing.T) {
	t.Run("missing link is created", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "new", "link")
		point, err := openBindMountPoint(link)
		if err != nil {
			t.Fatalf("Expected the mount point to be created, got: %v", err)
		}
		defer point.close()
		if point.fd < 0 || point.parentFD < 0 {
			t.Fatal("Expected a pinned descriptor for the new mount point")
		}
		info, err := os.Stat(link)
		if err != nil || !info.IsDir() {
			t.Fatalf("Expected the link directory to exist (%v)", err)
		}
	})

	t.Run("existing empty directory is kept", func(t *testing.T) {
		link := t.TempDir()
		point, err := openBindMountPoint(filepath.Join(link, "child"))
		if err != nil {
			t.Fatalf("Expected the mount point to resolve, got: %v", err)
		}
		defer point.close()
	})

	t.Run("non-empty directory only warns", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "entry"), []byte("x"), 0600); err != nil {
			t.Fatalf("Failed to create the entry: %v", err)
		}
		point, err := openBindMountPoint(dir)
		if err != nil {
			t.Fatalf("Expected the non-empty directory to be kept, got: %v", err)
		}
		defer point.close()
	})

	t.Run("symlink link is refused", func(t *testing.T) {
		dir := t.TempDir()
		symlink := filepath.Join(dir, "symlink")
		if err := os.Symlink(dir, symlink); err != nil {
			t.Fatalf("Failed to create the symlink: %v", err)
		}
		_, err := openBindMountPoint(symlink)
		if !errors.Is(err, ErrBindMountInvalidPath) || !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Fatalf("Expected the invalid-path classification, got: %v", err)
		}
		if err == nil || !strings.Contains(err.Error(), "exists as a symlink") {
			t.Fatalf("Expected the symlink wording, got: %v", err)
		}
	})

	t.Run("regular file link is refused", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
			t.Fatalf("Failed to create the file: %v", err)
		}
		_, err := openBindMountPoint(path)
		if !errors.Is(err, ErrBindMountInvalidPath) {
			t.Fatalf("Expected the invalid-path classification, got: %v", err)
		}
		if err == nil || !strings.Contains(err.Error(), "non-directory") {
			t.Fatalf("Expected the non-directory wording, got: %v", err)
		}
	})

	t.Run("parent escape link is refused", func(t *testing.T) {
		_, err := openBindMountPoint(t.TempDir() + string(filepath.Separator) + "..")
		if !errors.Is(err, ErrBindMountInvalidPath) || !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Fatalf("Expected the invalid-path classification, got: %v", err)
		}
		if err == nil || !strings.Contains(err.Error(), "must not contain ..") {
			t.Fatalf("Expected the parent-escape wording, got: %v", err)
		}
	})
}

func TestRejectMountedLink(t *testing.T) {
	t.Run("ordinary directory is accepted", func(t *testing.T) {
		if err := rejectMountedLink(t.TempDir()); err != nil {
			t.Fatalf("Expected an ordinary directory to be accepted, got: %v", err)
		}
	})

	t.Run("occupied mount point is refused with its occupant", func(t *testing.T) {
		err := rejectMountedLink("/")
		if !errors.Is(err, ErrBindMountInvalidPath) || !errors.Is(err, ErrBindMountPermanentFailure) {
			t.Fatalf("Expected the invalid-path classification, got: %v", err)
		}
		if !strings.Contains(err.Error(), "is already a mount point for a different target") {
			t.Fatalf("Expected the occupancy wording, got: %v", err)
		}
		if !strings.Contains(err.Error(), "mount ID ") {
			t.Fatalf("Expected the occupant to be named, got: %v", err)
		}
	})

	t.Run("unreadable mount table fails the check", func(t *testing.T) {
		tmp := t.TempDir()
		original := mountInfoPath
		mountInfoPath = filepath.Join(tmp, "definitely-missing")
		t.Cleanup(func() { mountInfoPath = original })

		err := rejectMountedLink(filepath.Join(tmp, "link"))
		if err == nil || !strings.Contains(err.Error(), "failed to check whether link") {
			t.Fatalf("Expected the mount table failure, got: %v", err)
		}
	})
}

func TestCreateBindMountMountFailureClassifications(t *testing.T) {
	tests := []struct {
		name   string
		errno  error
		wantIs func(error) bool
		notIs  func(error) bool
	}{
		{
			name:   "source disappears at mount time",
			errno:  syscall.ENOENT,
			wantIs: func(err error) bool { return errors.Is(err, ErrBindMountTargetNotReady) },
			notIs:  func(err error) bool { return errors.Is(err, ErrBindMountPermanentFailure) },
		},
		{
			name:  "permission failure",
			errno: syscall.EPERM,
			wantIs: func(err error) bool {
				return errors.Is(err, ErrBindMountPermission) && errors.Is(err, ErrBindMountPermanentFailure)
			},
		},
		{
			name:  "read-only filesystem",
			errno: syscall.EROFS,
			wantIs: func(err error) bool {
				return errors.Is(err, ErrBindMountPermission) && errors.Is(err, ErrBindMountPermanentFailure)
			},
		},
		{
			name:  "invalid parameter combination",
			errno: syscall.EINVAL,
			wantIs: func(err error) bool {
				return errors.Is(err, ErrBindMountInvalidPath) && errors.Is(err, ErrBindMountPermanentFailure)
			},
		},
		{
			name:   "not a directory",
			errno:  syscall.ENOTDIR,
			wantIs: func(err error) bool { return errors.Is(err, ErrBindMountPermanentFailure) },
			notIs:  func(err error) bool { return errors.Is(err, ErrBindMountInvalidPath) },
		},
		{
			name:   "transient failure",
			errno:  syscall.ENOMEM,
			wantIs: func(err error) bool { return err != nil },
			notIs:  func(err error) bool { return errors.Is(err, ErrBindMountPermanentFailure) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The mount must be the first failure: validation passes on the
			// unprivileged path because a fixture mount table carries the source
			// as an already-propagated mount point, so mount(2) is the next step.
			original := createMountFn
			createMountFn = func(string, string, string, uintptr, string) error { return tt.errno }
			t.Cleanup(func() { createMountFn = original })

			source := t.TempDir()
			useMountInfoForTest(t, source)
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Mkdir(link, 0755); err != nil {
				t.Fatalf("Failed to create the mount point: %v", err)
			}
			// isBindMounted/rejectMountedLink must both pass before mount(2):
			// different inodes and an ordinary directory satisfy them.
			err := CreateBindMount(source, link)
			if err == nil {
				t.Fatal("Expected the injected mount failure to surface")
			}
			if !tt.wantIs(err) {
				t.Fatalf("Unexpected classification: %v", err)
			}
			if tt.notIs != nil && tt.notIs(err) {
				t.Fatalf("Unexpected classification overlap: %v", err)
			}
		})
	}
}

func TestAttachModeSelection(t *testing.T) {
	t.Run("unknown mode falls back to symlink", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		if err := os.Mkdir(target, 0755); err != nil {
			t.Fatalf("Failed to create the target: %v", err)
		}
		linkPath := filepath.Join(dir, "link")
		if err := Attach(target, linkPath, AttachOptions{Mode: "not-a-mode"}); err != nil {
			t.Fatalf("Expected the symlink fallback to succeed, got: %v", err)
		}
		info, err := os.Lstat(linkPath)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("Expected a symlink fallback (%v)", err)
		}
	})

	t.Run("bind mount mode reaches the mount path", func(t *testing.T) {
		// The unprivileged environment cannot complete a bind mount; the
		// classification must prove the bind-mount path was selected.
		err := Attach(filepath.Join(t.TempDir(), "missing-target"),
			filepath.Join(t.TempDir(), "link"), AttachOptions{Mode: " bind_mount "})
		if !errors.Is(err, ErrBindMountTargetNotReady) {
			t.Fatalf("Expected the bind-mount path to classify the missing target, got: %v", err)
		}
	})
}
