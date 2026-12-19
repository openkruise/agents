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
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// mountInfoPath is the mount table of the current mount namespace; a variable
// so tests can inject fixture content.
//
//nolint:unused // consumed only by the linux-only bindmount path; see bindmount_linux.go
var mountInfoPath = "/proc/self/mountinfo"

// isMountPointFromReader reports whether path is a mount point in mountinfo.
// Each line looks like: 36 35 98:0 /mnt1 /mnt2 rw,noatime master:1 - ext3 /dev/root rw
// The fifth field (index 4) is the mount point path.
func isMountPointFromReader(r io.Reader, path string) (bool, error) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 5 {
			continue
		}
		if unescapeMountPath(fields[4]) == path {
			return true, nil
		}
	}
	return false, scanner.Err()
}

// mountPointOccupant describes the mount currently occupying path so a caller
// refusing to stack can name what is in the way. An empty string only loses
// detail; the refusal itself does not depend on it.
//
// Why it exists: when a destination is occupied, operators must tell a stale
// publish of the same volume apart from a mount placed by someone else — the
// two need completely different handling.
//
//nolint:unused // consumed only by the linux-only bindmount path; see bindmount_linux.go
func mountPointOccupant(path string) string {
	file, err := os.Open(mountInfoPath)
	if err != nil {
		return ""
	}
	defer file.Close()

	return mountPointOccupantFromReader(file, path)
}

// mountPointOccupantFromReader is the parsing half of mountPointOccupant, split
// out so the diagnosis can be pinned with fixture content on any platform.
func mountPointOccupantFromReader(r io.Reader, path string) string {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 6 || unescapeMountPath(fields[4]) != path {
			continue
		}
		// After the separator come fstype, mount source, and super options. The
		// number of optional fields between the per-mount options and the separator
		// varies by kernel version, so search for the separator instead of indexing.
		separator := -1
		for i := 6; i < len(fields); i++ {
			if fields[i] == "-" {
				separator = i
				break
			}
		}
		if separator < 0 || separator+2 >= len(fields) {
			return fmt.Sprintf("mount ID %s", fields[0])
		}
		// The root field is where this mount starts inside its own filesystem;
		// for a bind mount that is the source path operators need to inspect.
		return fmt.Sprintf("mount ID %s, %s from %s at %s",
			fields[0], fields[separator+1], fields[separator+2], unescapeMountPath(fields[3]))
	}
	return ""
}

// mountInfoEntry is one mount from mountinfo: its parent mount ID and whether
// it was already hardened (nosuid and nodev) at parse time.
//
//nolint:unused // consumed only by the linux-only bindmount path; see bindmount_linux.go
type mountInfoEntry struct {
	parentID uint64
	hardened bool
}

// mountInfoEntriesFromReader parses mountinfo into a mount-ID graph.
// Optional fields (shared:X master:Y propagate_from:Z unbindable, varying by
// kernel version) are positional noise here: the mount point is field 4 and the
// per-mount options are field 5 regardless of how many optional fields exist,
// so parsing is stable across kernels. Malformed lines are skipped; one dirty
// entry must not hide the mount a caller is waiting for.
//
//nolint:unused // consumed only by the linux-only bindmount path; see bindmount_linux.go
func mountInfoEntriesFromReader(r io.Reader) (map[uint64]mountInfoEntry, error) {
	entries := make(map[uint64]mountInfoEntry)
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 6 {
			continue
		}
		id, idErr := strconv.ParseUint(fields[0], 10, 64)
		parentID, parentErr := strconv.ParseUint(fields[1], 10, 64)
		if idErr != nil || parentErr != nil {
			continue
		}
		// Pad both sides with commas so the first and last options match fully
		// instead of hitting partial option names.
		options := "," + fields[5] + ","
		entries[id] = mountInfoEntry{
			parentID: parentID,
			hardened: strings.Contains(options, ",nosuid,") && strings.Contains(options, ",nodev,"),
		}
	}
	return entries, scanner.Err()
}

// mountTreeStateFromEntries walks the parsed mount-ID graph: it reports whether
// any mount descends from rootID and whether every mount in that subtree
// (including the root itself) carries nosuid and nodev.
//
//nolint:unused // consumed only by the linux-only bindmount path; see bindmount_linux.go
func mountTreeStateFromEntries(rootID uint64, entries map[uint64]mountInfoEntry) (hasNested, hardened bool, err error) {
	root, ok := entries[rootID]
	if !ok {
		return false, false, fmt.Errorf("bind mount ID %d is absent from mountinfo", rootID)
	}
	hardened = root.hardened
	for id, entry := range entries {
		if id == rootID || !mountInfoDescendsFrom(id, rootID, entries) {
			continue
		}
		hasNested = true
		hardened = hardened && entry.hardened
	}
	return hasNested, hardened, nil
}

// mountInfoDescendsFrom reports whether id is a descendant of rootID in the
// parent-ID graph. Cycles or missing parents return false: an entry that cannot
// be attached to rootID must not count as part of the subtree.
//
//nolint:unused // consumed only by the linux-only bindmount path; see bindmount_linux.go
func mountInfoDescendsFrom(id, rootID uint64, entries map[uint64]mountInfoEntry) bool {
	visited := make(map[uint64]struct{})
	for id != rootID {
		if _, ok := visited[id]; ok {
			return false
		}
		visited[id] = struct{}{}
		entry, ok := entries[id]
		if !ok || entry.parentID == id {
			return false
		}
		id = entry.parentID
	}
	return true
}

// unescapeMountPath decodes octal escapes in mountinfo paths. Linux represents
// spaces, tabs, newlines, and backslashes as \040, \011, \012, and \134.
func unescapeMountPath(path string) string {
	if !strings.Contains(path, `\`) {
		return path
	}

	var builder strings.Builder
	for i := 0; i < len(path); i++ {
		if path[i] == '\\' && i+3 < len(path) {
			if c, err := strconv.ParseUint(path[i+1:i+4], 8, 8); err == nil {
				builder.WriteByte(byte(c))
				i += 3
				continue
			}
		}
		builder.WriteByte(path[i])
	}
	return builder.String()
}
