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
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/openkruise/agents/pkg/agent-runtime/mountpath"
)

// mkdirAllPinned performs os.MkdirAll's work via the two-phase pinned-parent implementation, for verbatim comparison.
func mkdirAllPinned(dir string) error {
	pinned, err := walkExistingDir(dir)
	if err != nil {
		return err
	}
	fd, err := createMissingDirs(pinned)
	if err != nil {
		return err
	}
	return unix.Close(fd)
}

// TestCountDirEntriesAtRejectsParentEscape pins the diagnostic-path guard: the
// descriptor plus name select what is listed, and a path with a parent escape
// must be refused instead of being attached to the file wrapper.
func TestCountDirEntriesAtRejectsParentEscape(t *testing.T) {
	dir := t.TempDir()
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Failed to open the temp directory: %v", err)
	}
	defer func() { _ = unix.Close(fd) }()

	entries, err := countDirEntriesAt(fd, ".", dir+string(filepath.Separator)+"..")
	if entries != 0 {
		t.Fatalf("Expected no entries for a refused path, got: %d", entries)
	}
	if err == nil || !strings.Contains(err.Error(), "must not contain ..") {
		t.Fatalf("Expected the parent-escape refusal, got: %v", err)
	}
}

// TestResolveLinkAtRefusesUnknownDescriptor pins the resolving-open failure:
// resolving through an invalid parent descriptor reports Mkdir's EEXIST shape.
func TestResolveLinkAtRefusesUnknownDescriptor(t *testing.T) {
	followed := 0
	fd, err := resolveLinkAt(-1, "component", "/origin", &followed)
	if fd != -1 {
		t.Fatal("Expected no descriptor from an unusable parent descriptor")
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || !errors.Is(err, unix.EEXIST) {
		t.Fatalf("Expected a mkdir-shaped EEXIST, got: %v", err)
	}
}

// TestResolveLinkAtSkipsDotComponents pins the pending loop: a dot component
// consumes no resolution budget and keeps the walk alive.
func TestResolveLinkAtSkipsDotComponents(t *testing.T) {
	dir := t.TempDir()
	dirFD, err := unix.Open(dir, pinnedDirFlags, 0)
	if err != nil {
		t.Fatalf("Failed to open the temp directory: %v", err)
	}
	defer func() { _ = unix.Close(dirFD) }()

	followed := 0
	fd, err := resolveLinkAt(dirFD, ".", dir, &followed)
	if err != nil {
		t.Fatalf("Expected the dot component to be skipped, got: %v", err)
	}
	if fd < 0 {
		t.Fatal("Expected a usable descriptor back")
	}
	_ = unix.Close(fd)
}

// TestResolveLinkAtKeepsTheLinkBudget pins the follow cap: a looping link
// cannot outlast the shared link budget.
func TestResolveLinkAtKeepsTheLinkBudget(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink("loop", filepath.Join(dir, "loop")); err != nil {
		t.Fatalf("Failed to create a looping symlink: %v", err)
	}
	dirFD, err := unix.Open(dir, pinnedDirFlags, 0)
	if err != nil {
		t.Fatalf("Failed to open the temp directory: %v", err)
	}
	defer func() { _ = unix.Close(dirFD) }()

	followed := maxFollowedLinks
	fd, err := resolveLinkAt(dirFD, "loop", filepath.Join(dir, "loop"), &followed)
	if fd != -1 {
		t.Fatal("Expected the loop to be refused after the budget")
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || !errors.Is(err, unix.EEXIST) {
		t.Fatalf("Expected a mkdir-shaped EEXIST, got: %v", err)
	}
}

// TestCountDirEntriesAtMissingEntryKeepsPathError pins the open failure shape.
func TestCountDirEntriesAtMissingEntryKeepsPathError(t *testing.T) {
	dir := t.TempDir()
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Failed to open the temp directory: %v", err)
	}
	defer func() { _ = unix.Close(fd) }()

	missing := filepath.Join(dir, "missing")
	entries, err := countDirEntriesAt(fd, "missing", missing)
	if entries != 0 {
		t.Fatalf("Expected no entries, got: %d", entries)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || !errors.Is(err, unix.ENOENT) {
		t.Fatalf("Expected an ENOENT PathError, got: %v", err)
	}
}

// TestRevalidatePinnedKeepsCleanVerdicts pins the revalidation wrapper: entry
// validation applies to a cleanly walked parent without error.
func TestRevalidatePinnedKeepsCleanVerdicts(t *testing.T) {
	dir := t.TempDir()
	pinned, err := walkExistingDir(dir)
	if err != nil {
		t.Fatalf("Failed to walk the temp directory: %v", err)
	}
	defer func() { _ = unix.Close(pinned.fd) }()

	if err := revalidatePinned(pinned, "child"); err != nil {
		t.Fatalf("Expected a clean pinned parent to revalidate, got: %v", err)
	}
}

// TestPinnedWalkMatchesMkdirAll pins compatibility: on the same directory tree,
// the pinned-parent implementation returns verbatim-identical failures to os.MkdirAll, and on success the directory lands at the same position.
func TestPinnedWalkMatchesMkdirAll(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, root string) string // returns the directory to create
		fails bool
	}{
		{name: "missing components under a real directory", setup: func(t *testing.T, root string) string {
			return filepath.Join(root, "real", "a", "b")
		}},
		{name: "symlinked parent is followed", setup: func(t *testing.T, root string) string {
			mustSymlink(t, filepath.Join(root, "real"), filepath.Join(root, "alias"))
			return filepath.Join(root, "alias", "a", "b")
		}},
		{name: "relative symlink with a parent segment", setup: func(t *testing.T, root string) string {
			mustSymlink(t, filepath.Join("..", filepath.Base(root), "real"), filepath.Join(root, "rel"))
			return filepath.Join(root, "rel", "c")
		}},
		{name: "dangling symlink parent", fails: true, setup: func(t *testing.T, root string) string {
			mustSymlink(t, filepath.Join(root, "missing"), filepath.Join(root, "dangling"))
			return filepath.Join(root, "dangling", "sub")
		}},
		{name: "dangling symlink as the directory itself", fails: true, setup: func(t *testing.T, root string) string {
			mustSymlink(t, filepath.Join(root, "missing"), filepath.Join(root, "dangling"))
			return filepath.Join(root, "dangling")
		}},
		{name: "symlink chain ending dangling", fails: true, setup: func(t *testing.T, root string) string {
			mustSymlink(t, filepath.Join(root, "missing"), filepath.Join(root, "b"))
			mustSymlink(t, filepath.Join(root, "b"), filepath.Join(root, "a"))
			return filepath.Join(root, "a", "sub")
		}},
		{name: "regular file component", fails: true, setup: func(t *testing.T, root string) string {
			return filepath.Join(root, "file", "sub")
		}},
		{name: "regular file as the directory itself", fails: true, setup: func(t *testing.T, root string) string {
			return filepath.Join(root, "file")
		}},
		{name: "symlink to a regular file", fails: true, setup: func(t *testing.T, root string) string {
			mustSymlink(t, filepath.Join(root, "file"), filepath.Join(root, "alias"))
			return filepath.Join(root, "alias", "sub")
		}},
		{name: "symlink target crossing a regular file", fails: true, setup: func(t *testing.T, root string) string {
			mustSymlink(t, filepath.Join(root, "file", "x"), filepath.Join(root, "alias"))
			return filepath.Join(root, "alias", "sub")
		}},
		{name: "symlink loop", fails: true, setup: func(t *testing.T, root string) string {
			mustSymlink(t, filepath.Join(root, "loop"), filepath.Join(root, "loop"))
			return filepath.Join(root, "loop", "sub")
		}},
		{name: "links across components exceed the kernel budget", fails: true, setup: func(t *testing.T, root string) string {
			// Each component takes 25 hops, each under 40 on its own, but 50 in total exceeds the kernel's per-resolution limit.
			mustChain(t, root, "a", 25, "realA")
			mustChain(t, filepath.Join(root, "realA"), "b", 25, "realB")
			return filepath.Join(root, "a0", "b0", "c")
		}},
		{name: "trailing slash on a link to a regular file", fails: true, setup: func(t *testing.T, root string) string {
			mustSymlink(t, filepath.Join(root, "file")+"/", filepath.Join(root, "alias"))
			return filepath.Join(root, "alias", "sub")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for _, dir := range []string{"real", "realA", filepath.Join("realA", "realB")} {
				if err := os.Mkdir(filepath.Join(root, dir), 0755); err != nil {
					t.Fatalf("Failed to create %s: %v", dir, err)
				}
			}
			if err := os.WriteFile(filepath.Join(root, "file"), nil, 0644); err != nil {
				t.Fatalf("Failed to create regular file: %v", err)
			}
			dir := tt.setup(t, root)

			pinnedErr := mkdirAllPinned(dir)
			if !tt.fails {
				if pinnedErr != nil {
					t.Fatalf("Expected success, actual: %v", pinnedErr)
				}
				if info, err := os.Stat(dir); err != nil || !info.IsDir() {
					t.Fatalf("Expected %s to resolve to a directory, err: %v", dir, err)
				}
				return
			}
			// In failure scenarios neither implementation creates anything, so both can be compared in sequence on the same tree.
			mkdirAllErr := os.MkdirAll(dir, 0755)
			if pinnedErr == nil || mkdirAllErr == nil {
				t.Fatalf("Expected both to fail, pinned: %v, MkdirAll: %v", pinnedErr, mkdirAllErr)
			}
			if pinnedErr.Error() != mkdirAllErr.Error() {
				t.Errorf("Wording drifted from os.MkdirAll\n  pinned:   %v\n  MkdirAll: %v", pinnedErr, mkdirAllErr)
			}
			if !errors.Is(pinnedErr, errors.Unwrap(mkdirAllErr)) {
				t.Errorf("Errno drifted from os.MkdirAll, pinned: %v, MkdirAll: %v", pinnedErr, mkdirAllErr)
			}
		})
	}
}

// TestPinnedWalkKeepsPathLengthLimit pins the over-long-path verdict: *at calls
// are not subject to the whole-path length limit, so the pinned-parent implementation must report the same error at the same level where os.MkdirAll fails.
// Each side builds its own tree (both create the shorter directories before failing); the root paths have equal length and are substituted when comparing.
func TestPinnedWalkKeepsPathLengthLimit(t *testing.T) {
	pinnedRoot, stdRoot := t.TempDir(), t.TempDir()
	if len(pinnedRoot) != len(stdRoot) {
		t.Skipf("temp roots differ in length: %q vs %q", pinnedRoot, stdRoot)
	}
	suffix := strings.TrimPrefix(longPathUnder(pinnedRoot, pathMax+300), pinnedRoot)

	pinnedErr := mkdirAllPinned(pinnedRoot + suffix)
	mkdirAllErr := os.MkdirAll(stdRoot+suffix, 0755)
	if pinnedErr == nil || mkdirAllErr == nil {
		t.Fatalf("Expected both to fail, pinned: %v, MkdirAll: %v", pinnedErr, mkdirAllErr)
	}
	if !errors.Is(pinnedErr, syscall.ENAMETOOLONG) {
		t.Errorf("Expected ENAMETOOLONG, actual: %v", pinnedErr)
	}
	pinnedText := strings.ReplaceAll(pinnedErr.Error(), pinnedRoot, "ROOT")
	stdText := strings.ReplaceAll(mkdirAllErr.Error(), stdRoot, "ROOT")
	if pinnedText != stdText {
		t.Errorf("Wording drifted from os.MkdirAll\n  pinned:   %s\n  MkdirAll: %s", pinnedText, stdText)
	}
}

// TestCreateSymlinkEntryKeepsLinkLengthLimit pins the verdict when the parent is
// within limits but link itself is over-long: the original implementation fails at Lstat(link); this must give the same diagnosis and create no symlink.
func TestCreateSymlinkEntryKeepsLinkLengthLimit(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatalf("Failed to create target: %v", err)
	}
	parent := root
	for len(parent)+1+250 < pathMax {
		parent = filepath.Join(parent, strings.Repeat("d", 250))
	}
	link := filepath.Join(parent, strings.Repeat("l", 250))

	err := createSymlinkEntry(target, link)
	_, lstatErr := os.Lstat(link)
	if lstatErr == nil {
		t.Fatal("Expected the overlong link path to stay unusable")
	}
	want := fmt.Sprintf("failed to stat link path: %v: %v", lstatErr, ErrSymlinkPermanent)
	if err == nil || err.Error() != want {
		t.Errorf("Wording drifted\n  actual: %v\n  want:   %s", err, want)
	}
}

// TestCreateSymlinkFollowsSymlinkedParent pins the existing contract: a harmless
// symlinked parent path succeeds as usual, and the symlink lands in the directory it resolves to.
func TestCreateSymlinkFollowsSymlinkedParent(t *testing.T) {
	tempDir := t.TempDir()
	target := filepath.Join(tempDir, "target")
	realParent := filepath.Join(tempDir, "real")
	for _, dir := range []string{target, realParent} {
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatalf("Failed to create %s: %v", dir, err)
		}
	}
	mustSymlink(t, realParent, filepath.Join(tempDir, "alias"))

	if err := CreateSymlink(target, filepath.Join(tempDir, "alias", "new", "link")); err != nil {
		t.Fatalf("Expected a symlinked parent to be followed, actual: %v", err)
	}
	resolved, err := os.Readlink(filepath.Join(realParent, "new", "link"))
	if err != nil || resolved != target {
		t.Fatalf("Expected the link under the resolved parent, readlink: %q, err: %v", resolved, err)
	}
}

// TestCreateSymlinkDanglingParentKeepsWording pins the dangling-parent diagnosis to be verbatim-identical to the string-path implementation.
func TestCreateSymlinkDanglingParentKeepsWording(t *testing.T) {
	tempDir := t.TempDir()
	target := filepath.Join(tempDir, "target")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatalf("Failed to create target: %v", err)
	}
	dangling := filepath.Join(tempDir, "dangling")
	mustSymlink(t, filepath.Join(tempDir, "missing"), dangling)
	linkPath := filepath.Join(dangling, "link")

	mkdirAllErr := os.MkdirAll(dangling, 0755)
	if mkdirAllErr == nil {
		t.Fatal("Expected os.MkdirAll to refuse a dangling parent")
	}
	want := fmt.Sprintf("failed to create parent directory %s: %v: %v", dangling, mkdirAllErr, ErrSymlinkPermanent)

	err := CreateSymlink(target, linkPath)
	if !errors.Is(err, ErrSymlinkPermanent) {
		t.Fatalf("Expected the permanent classification, actual: %v", err)
	}
	if err.Error() != want {
		t.Errorf("Wording drifted\n  actual: %v\n  want:   %s", err, want)
	}
}

// TestCreateSymlinkRevalidatesPinnedParent reproduces the parent being swapped
// after the under-lock recheck for a symlink into a protected directory: it must be refused as an unsafe path, and no symlink may appear in the protected directory.
func TestCreateSymlinkRevalidatesPinnedParent(t *testing.T) {
	tempDir := t.TempDir()
	target := filepath.Join(tempDir, "target")
	protected := filepath.Join(tempDir, "bin")
	parent := filepath.Join(tempDir, "parent")
	for _, dir := range []string{target, protected, parent} {
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatalf("Failed to create %s: %v", dir, err)
		}
	}
	t.Setenv("PATH", protected)
	swapParentBeforePin(t, parent, protected)

	err := CreateSymlink(target, filepath.Join(parent, "data"))
	if !errors.Is(err, mountpath.ErrUnsafeMountPath) {
		t.Fatalf("Expected the pinned parent to be rejected, actual: %v", err)
	}
	if _, statErr := os.Lstat(filepath.Join(protected, "data")); !os.IsNotExist(statErr) {
		t.Errorf("Expected nothing published inside the protected directory, stat err: %v", statErr)
	}
}

// swapParentBeforePin makes beforePinFn replace parent with a symlink to redirect
// before the parent is pinned, reproducing a workload process replacing the path after the under-lock recheck.
func swapParentBeforePin(t *testing.T, parent, redirect string) {
	t.Helper()
	original := beforePinFn
	t.Cleanup(func() { beforePinFn = original })
	beforePinFn = func() {
		if err := os.Rename(parent, parent+"-moved"); err != nil {
			t.Errorf("Failed to move the parent away: %v", err)
			return
		}
		if err := os.Symlink(redirect, parent); err != nil {
			t.Errorf("Failed to swap in the redirecting symlink: %v", err)
		}
	}
}

// TestCreateSymlinkPublicationKeepsNormalResults pins the existing results when
// the path was untouched: under a real parent directory and a legitimate parent symlink, creation, replacement, idempotency, and parent backfill all succeed as usual and the user sees the symlink through the requested path; one confirmation before touching the entry and one at each success exit, and the idempotent case never deletes and recreates.
func TestCreateSymlinkPublicationKeepsNormalResults(t *testing.T) {
	parents := []struct {
		name      string
		requested func(tree publicationTree) string
	}{
		{name: "real parent", requested: func(tree publicationTree) string { return tree.realA }},
		{name: "symlinked parent", requested: func(tree publicationTree) string { return tree.alias }},
	}
	for _, parent := range parents {
		t.Run(parent.name, func(t *testing.T) {
			for _, state := range publicationStates {
				t.Run(state.name, func(t *testing.T) {
					tree := newPublicationTree(t)
					linkPath := filepath.Join(parent.requested(tree), "link")
					entry := filepath.Join(tree.realA, "link")
					state.setup(t, tree, entry)
					before := snapshotEntry(t, entry)
					calls := wrapPublicationConfirmation(t, func(_ int, confirm func() error) error { return confirm() })

					if err := CreateSymlink(tree.target, linkPath); err != nil {
						t.Fatalf("Expected success, actual: %v", err)
					}
					if *calls != 2 {
						t.Errorf("Expected one confirmation before the entry changes and one at the exit, actual: %d", *calls)
					}
					assertLinkTarget(t, linkPath, tree.target)
					assertLinkTarget(t, entry, tree.target)
					if state.idempotent {
						assertEntryUnchanged(t, entry, before)
					}
				})
			}

			t.Run("missing parents", func(t *testing.T) {
				tree := newPublicationTree(t)
				linkPath := filepath.Join(parent.requested(tree), "a", "b", "link")
				// A directory created with 0755 in the same process and umask serves as the permission reference.
				reference := filepath.Join(tree.root, "reference")
				if err := os.Mkdir(reference, 0755); err != nil {
					t.Fatalf("Failed to create the reference directory: %v", err)
				}
				referenceInfo, err := os.Stat(reference)
				if err != nil {
					t.Fatalf("Failed to stat the reference directory: %v", err)
				}
				calls := wrapPublicationConfirmation(t, func(_ int, confirm func() error) error { return confirm() })

				if err := CreateSymlink(tree.target, linkPath); err != nil {
					t.Fatalf("Expected success, actual: %v", err)
				}
				if *calls != 2 {
					t.Errorf("Expected one confirmation before the entry changes and one at the exit, actual: %d", *calls)
				}
				assertLinkTarget(t, linkPath, tree.target)
				assertLinkTarget(t, filepath.Join(tree.realA, "a", "b", "link"), tree.target)
				for _, dir := range []string{filepath.Join(tree.realA, "a"), filepath.Join(tree.realA, "a", "b")} {
					info, err := os.Lstat(dir)
					if err != nil || !info.IsDir() || info.Mode().Perm() != referenceInfo.Mode().Perm() {
						t.Errorf("Expected %s created as a directory with %v, info: %v, err: %v",
							dir, referenceInfo.Mode().Perm(), info, err)
					}
				}
			})
		})
	}
}

// TestCreateSymlinkPublicationRejectsSwappedParent reproduces the parent path
// being replaced after the pre-operation confirmation passes but before returning: neither success exit may return success, and the error stays retryable; the symlink stays in the pinned directory, the idempotent case leaves the existing correct symlink untouched, and nothing is rolled back or republished along the changed string path.
func TestCreateSymlinkPublicationRejectsSwappedParent(t *testing.T) {
	for _, swap := range parentSwaps {
		t.Run(swap.name, func(t *testing.T) {
			for _, state := range publicationStates {
				t.Run(state.name, func(t *testing.T) {
					tree := newPublicationTree(t)
					linkPath := filepath.Join(swap.requested(tree), "link")
					state.setup(t, tree, filepath.Join(tree.realA, "link"))
					before := snapshotEntry(t, filepath.Join(tree.realA, "link"))
					calls := wrapPublicationConfirmation(t, func(call int, confirm func() error) error {
						err := confirm()
						if call == 1 {
							if err != nil {
								t.Errorf("Expected the first confirmation to pass on the untouched path, actual: %v", err)
							}
							swap.swap(t, tree)
						}
						return err
					})

					err := CreateSymlink(tree.target, linkPath)
					assertRetryablePublicationError(t, err)
					if *calls != 2 {
						t.Errorf("Expected the exit confirmation to catch the swap, actual calls: %d", *calls)
					}
					entry := filepath.Join(swap.pinned(tree), "link")
					assertLinkTarget(t, entry, tree.target)
					if state.idempotent {
						assertEntryUnchanged(t, entry, before)
					}
					if _, statErr := os.Lstat(filepath.Join(swap.redirected(tree), "link")); !os.IsNotExist(statErr) {
						t.Errorf("Expected nothing published through the changed path, stat err: %v", statErr)
					}
				})
			}
		})
	}
}

// TestCreateSymlinkPublicationRejectsSwapBeforeEntryChanges reproduces the parent
// path being replaced after the directory backfill but before deciding on the entry: the pre-operation confirmation refuses immediately, and existing entries in the pinned directory are preserved as is.
func TestCreateSymlinkPublicationRejectsSwapBeforeEntryChanges(t *testing.T) {
	for _, swap := range parentSwaps {
		t.Run(swap.name, func(t *testing.T) {
			for _, state := range publicationStates {
				t.Run(state.name, func(t *testing.T) {
					tree := newPublicationTree(t)
					linkPath := filepath.Join(swap.requested(tree), "link")
					state.setup(t, tree, filepath.Join(tree.realA, "link"))
					before := snapshotEntry(t, filepath.Join(tree.realA, "link"))
					calls := wrapPublicationConfirmation(t, func(call int, confirm func() error) error {
						if call == 1 {
							swap.swap(t, tree)
						}
						return confirm()
					})

					err := CreateSymlink(tree.target, linkPath)
					assertRetryablePublicationError(t, err)
					if *calls != 1 {
						t.Errorf("Expected the refusal before any entry change, actual calls: %d", *calls)
					}
					assertEntryUnchanged(t, filepath.Join(swap.pinned(tree), "link"), before)
					if _, statErr := os.Lstat(filepath.Join(swap.redirected(tree), "link")); !os.IsNotExist(statErr) {
						t.Errorf("Expected nothing published through the changed path, stat err: %v", statErr)
					}
				})
			}
		})
	}
}

// TestConfirmSymlinkPublicationKeepsValidatedBaseline pins that the baseline is
// taken at validation time: after validation the pinned directory is moved away together with its alias and the missing components are backfilled; the confirmation must refuse against the original baseline and never accept the new post-backfill location.
func TestConfirmSymlinkPublicationKeepsValidatedBaseline(t *testing.T) {
	tree := newPublicationTree(t)
	linkPath := filepath.Join(tree.alias, "a", "b", "link")
	pinned, err := walkExistingDir(filepath.Dir(linkPath))
	if err != nil {
		t.Fatalf("Failed to pin the parent: %v", err)
	}
	baseline, err := validatedPinnedParent(pinned, filepath.Base(linkPath))
	if err != nil || baseline == "" {
		_ = unix.Close(pinned.fd)
		t.Fatalf("Expected a validated baseline, baseline: %q, err: %v", baseline, err)
	}

	moved := tree.realA + "-moved"
	moveDir(t, tree.realA, moved)
	retargetSymlink(t, tree.alias, moved)
	parentFD, err := createMissingDirs(pinned)
	if err != nil {
		t.Fatalf("Failed to create the missing parents: %v", err)
	}
	defer func() { _ = unix.Close(parentFD) }()
	if _, err := os.Stat(filepath.Join(moved, "a", "b")); err != nil {
		t.Fatalf("Expected the missing parents under the moved directory: %v", err)
	}

	assertRetryablePublicationError(t, confirmSymlinkPublication(parentFD, baseline, linkPath))

	// Control: the requested path still resolves to the pinned directory; a baseline
	// taken after the backfill would accept the new location, proving the refusal above comes only from the baseline saved at validation time.
	late, err := renderedPath(parentFD)
	if err != nil {
		t.Fatalf("Failed to render the created parent: %v", err)
	}
	if err := confirmSymlinkPublication(parentFD, late, linkPath); err != nil {
		t.Errorf("Expected a baseline taken after the move to accept it, actual: %v", err)
	}
}

// TestConfirmSymlinkPublicationDegradesWithoutRenderedPath pins the compatible
// degradation when the kernel-rendered path is unavailable: unavailable at validation returns an empty baseline, and the confirmation seeing an empty baseline passes immediately without accessing the descriptor or the requested path for the new confirmation; unavailable only at confirmation likewise warns and keeps the string-path verdict.
func TestConfirmSymlinkPublicationDegradesWithoutRenderedPath(t *testing.T) {
	root := t.TempDir()
	// The requested path's parent does not exist: the confirmation would fail if it accessed the requested path.
	linkPath := filepath.Join(root, "missing", "link")

	t.Run("rendering failure at validation yields an empty baseline", func(t *testing.T) {
		baseline, err := validatedPinnedParent(pinnedDir{fd: -1, path: root}, "link")
		if err != nil || baseline != "" {
			t.Fatalf("Expected the empty-baseline fallback, baseline: %q, err: %v", baseline, err)
		}
	})

	t.Run("empty baseline skips the confirmation", func(t *testing.T) {
		if err := confirmSymlinkPublication(-1, "", linkPath); err != nil {
			t.Errorf("Expected no access through the descriptor, actual: %v", err)
		}
		fd, err := unix.Open(root, pinnedDirFlags, 0)
		if err != nil {
			t.Fatalf("Failed to open %s: %v", root, err)
		}
		defer func() { _ = unix.Close(fd) }()
		// A valid descriptor's rendered path can never equal the empty baseline: returning nil proves no comparison happened.
		if err := confirmSymlinkPublication(fd, "", linkPath); err != nil {
			t.Errorf("Expected the empty baseline to skip the confirmation, actual: %v", err)
		}
	})

	t.Run("rendering failure at confirmation keeps the string-path verdict", func(t *testing.T) {
		if err := confirmSymlinkPublication(-1, root, linkPath); err != nil {
			t.Errorf("Expected the rendering failure to fall back, actual: %v", err)
		}
	})
}

// TestConfirmSymlinkPublicationRejectsDisappearedParent pins the reopened-parent
// failure: when the requested parent path can no longer be reopened while
// confirming, the confirmation reports the failure instead of letting the
// publication pass along a path that no longer resolves to the pinned directory.
func TestConfirmSymlinkPublicationRejectsDisappearedParent(t *testing.T) {
	root := t.TempDir()
	fd, err := unix.Open(root, pinnedDirFlags, 0)
	if err != nil {
		t.Fatalf("Failed to open %s: %v", root, err)
	}
	defer func() { _ = unix.Close(fd) }()
	rendered, err := renderedPath(fd)
	if err != nil {
		t.Skipf("Cannot render the pinned parent: %v", err)
	}

	// The requested parent underneath the rendered root does not exist, so
	// reopening it fails and the confirmation surfaces the refusal.
	linkPath := filepath.Join(rendered, "gone", "link")
	err = confirmSymlinkPublication(fd, rendered, linkPath)
	if err == nil {
		t.Fatal("Expected the disappeared parent to be refused, actual: nil")
	}
	if !strings.Contains(err.Error(), "failed to reopen requested symlink parent") {
		t.Fatalf("Unexpected error wording: %v", err)
	}
	assertRetryablePublicationError(t, err)
}

// storageCLIPermanentMarkers are the text markers downstream executors use to
// classify permanent failures. Publication-confirmation failures must stay
// retryable, so none of them may appear in the error wording.
var storageCLIPermanentMarkers = []string{
	"directory is not empty",
	"link path exists as a non-directory",
	"link path cannot be empty",
	"target is not a directory",
	"failed to remove empty directory for symlink",
	"failed to remove incorrect symlink",
	"unknown command",
	"unknown flag",
}

// publicationTree is the directory tree shared by the publication-confirmation cases: target, realA, and realB under root, with alias pointing at realA.
type publicationTree struct {
	root, target, realA, realB, alias string
}

func newPublicationTree(t *testing.T) publicationTree {
	t.Helper()
	root := t.TempDir()
	tree := publicationTree{
		root:   root,
		target: filepath.Join(root, "target"),
		realA:  filepath.Join(root, "realA"),
		realB:  filepath.Join(root, "realB"),
		alias:  filepath.Join(root, "alias"),
	}
	for _, dir := range []string{tree.target, tree.realA, tree.realB} {
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatalf("Failed to create %s: %v", dir, err)
		}
	}
	mustSymlink(t, tree.realA, tree.alias)
	return tree
}

// publicationStates are the initial states covered by both success exits: new
// creation, replacing an incorrect symlink, replacing an empty directory, and idempotency on a correct symlink. setup arranges the entry named link inside the pinned directory.
var publicationStates = []struct {
	name       string
	idempotent bool
	setup      func(t *testing.T, tree publicationTree, entry string)
}{
	{name: "new link", setup: func(*testing.T, publicationTree, string) {}},
	{name: "symlink to another target", setup: func(t *testing.T, tree publicationTree, entry string) {
		mustSymlink(t, filepath.Join(tree.root, "other"), entry)
		agePublishedEntry(t, entry)
	}},
	{name: "empty directory", setup: func(t *testing.T, _ publicationTree, entry string) {
		if err := os.Mkdir(entry, 0755); err != nil {
			t.Fatalf("Failed to create the empty directory: %v", err)
		}
		agePublishedEntry(t, entry)
	}},
	{name: "correct symlink", idempotent: true, setup: func(t *testing.T, tree publicationTree, entry string) {
		mustSymlink(t, tree.target, entry)
		agePublishedEntry(t, entry)
	}},
}

// parentSwaps are the changes that may happen to the parent path between the two
// confirmations. requested is link's parent path in the request; after the change the pinned directory sits at pinned and the landing spot is still under it; redirected is where republishing along the changed string path would land, and nothing may appear there.
var parentSwaps = []struct {
	name       string
	requested  func(tree publicationTree) string
	swap       func(t *testing.T, tree publicationTree)
	pinned     func(tree publicationTree) string
	redirected func(tree publicationTree) string
}{
	{
		// realA did not move; the rendered path is unchanged, so only the identity comparison can catch it.
		name:       "alias retargeted",
		requested:  func(tree publicationTree) string { return tree.alias },
		swap:       func(t *testing.T, tree publicationTree) { retargetSymlink(t, tree.alias, tree.realB) },
		pinned:     func(tree publicationTree) string { return tree.realA },
		redirected: func(tree publicationTree) string { return tree.realB },
	},
	{
		// The alias follows the directory; the requested path still resolves to the pinned directory, so only the rendered path can catch it.
		name:      "pinned directory moved with its alias",
		requested: func(tree publicationTree) string { return tree.alias },
		swap: func(t *testing.T, tree publicationTree) {
			moveDir(t, tree.realA, tree.realA+"-moved")
			retargetSymlink(t, tree.alias, tree.realA+"-moved")
		},
		pinned:     func(tree publicationTree) string { return tree.realA + "-moved" },
		redirected: func(tree publicationTree) string { return tree.realA },
	},
	{
		name:       "pinned directory moved away",
		requested:  func(tree publicationTree) string { return tree.realA },
		swap:       func(t *testing.T, tree publicationTree) { moveDir(t, tree.realA, tree.realA+"-moved") },
		pinned:     func(tree publicationTree) string { return tree.realA + "-moved" },
		redirected: func(tree publicationTree) string { return tree.realA },
	},
}

// wrapPublicationConfirmation wraps the real publication confirmation with wrap
// and returns the cumulative call count: wrap receives which call this is (starting at 1) and the real confirmation. It rewrites the package-level entry, so cases must not run in parallel; restored on cleanup.
func wrapPublicationConfirmation(t *testing.T, wrap func(call int, confirm func() error) error) *int {
	t.Helper()
	original := confirmSymlinkPublicationFn
	t.Cleanup(func() { confirmSymlinkPublicationFn = original })
	calls := 0
	confirmSymlinkPublicationFn = func(parentFD int, validatedParent, link string) error {
		calls++
		return wrap(calls, func() error { return original(parentFD, validatedParent, link) })
	}
	return &calls
}

// assertRetryablePublicationError asserts the publication-confirmation failure
// stays unclassified and retryable: no permanent-failure or unsafe-path sentinel, and none of the wording downstream uses to stop retrying.
func assertRetryablePublicationError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("Expected the publication to be refused, actual: nil")
	}
	if errors.Is(err, ErrSymlinkPermanent) {
		t.Errorf("Expected a retryable error, actual permanent: %v", err)
	}
	if errors.Is(err, mountpath.ErrUnsafeMountPath) {
		t.Errorf("Expected a retryable error, actual unsafe path: %v", err)
	}
	for _, marker := range storageCLIPermanentMarkers {
		if strings.Contains(err.Error(), marker) {
			t.Errorf("Expected no permanent-failure marker, found %q in: %v", marker, err)
		}
	}
}

// assertLinkTarget asserts entry is a symlink pointing at target.
func assertLinkTarget(t *testing.T, entry, target string) {
	t.Helper()
	if got, err := os.Readlink(entry); err != nil || got != target {
		t.Errorf("Expected %s -> %s, readlink: %q, err: %v", entry, target, got, err)
	}
}

// agePublishedEntry shifts the entry's own timestamps (not following the symlink)
// into the past: a deleted-and-recreated entry carries the current time, detectable even if the inode number was reused.
func agePublishedEntry(t *testing.T, entry string) {
	t.Helper()
	old := unix.NsecToTimespec(time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, entry, []unix.Timespec{old, old}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatalf("Failed to age %s: %v", entry, err)
	}
}

// entrySnapshot records the entry's identity to assert it was not deleted, replaced, or recreated.
type entrySnapshot struct {
	info   os.FileInfo // nil means it does not exist
	target string      // symlink content
}

func snapshotEntry(t *testing.T, entry string) entrySnapshot {
	t.Helper()
	info, err := os.Lstat(entry)
	if os.IsNotExist(err) {
		return entrySnapshot{}
	}
	if err != nil {
		t.Fatalf("Failed to lstat %s: %v", entry, err)
	}
	snapshot := entrySnapshot{info: info}
	if info.Mode()&os.ModeSymlink != 0 {
		if snapshot.target, err = os.Readlink(entry); err != nil {
			t.Fatalf("Failed to read %s: %v", entry, err)
		}
	}
	return snapshot
}

// assertEntryUnchanged asserts entry is still the entry recorded in before (possibly moved with a parent rename).
func assertEntryUnchanged(t *testing.T, entry string, before entrySnapshot) {
	t.Helper()
	after := snapshotEntry(t, entry)
	if before.info == nil || after.info == nil {
		if (before.info == nil) != (after.info == nil) {
			t.Errorf("Expected %s to keep its existence, existed: %v, exists: %v",
				entry, before.info != nil, after.info != nil)
		}
		return
	}
	if !os.SameFile(before.info, after.info) || before.info.Mode() != after.info.Mode() ||
		!before.info.ModTime().Equal(after.info.ModTime()) || before.target != after.target {
		t.Errorf("Expected %s to be left untouched, before: %v %v -> %q, after: %v %v -> %q", entry,
			before.info.Mode(), before.info.ModTime(), before.target, after.info.Mode(), after.info.ModTime(), after.target)
	}
}

// moveDir renames a directory, reproducing a workload process moving the pinned directory between confirmations.
func moveDir(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatalf("Failed to move %s to %s: %v", from, to, err)
	}
}

// retargetSymlink points the symlink link at target, reproducing a workload process retargeting the parent path between confirmations.
func retargetSymlink(t *testing.T, link, target string) {
	t.Helper()
	if err := os.Remove(link); err != nil {
		t.Fatalf("Failed to remove %s: %v", link, err)
	}
	mustSymlink(t, target, link)
}

// mustChain builds the symlink chain name0 → name1 → … → final under dir; resolving name0 requires following n links.
func mustChain(t *testing.T, dir, name string, n int, final string) {
	t.Helper()
	for i := 0; i < n; i++ {
		next := final
		if i+1 < n {
			next = fmt.Sprintf("%s%d", name, i+1)
		}
		mustSymlink(t, next, filepath.Join(dir, fmt.Sprintf("%s%d", name, i)))
	}
}

// longPathUnder returns a path under root made of 250-byte components with length at least min.
func longPathUnder(root string, min int) string {
	path := root
	for len(path) < min {
		path = filepath.Join(path, strings.Repeat("d", 250))
	}
	return path
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("Failed to create symlink %s -> %s: %v", link, target, err)
	}
}
