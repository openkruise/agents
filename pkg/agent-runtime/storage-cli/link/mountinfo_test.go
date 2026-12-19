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
	"strings"
	"testing"
)

// mountInfoSample contains synthetic mountinfo records; field five is the mount point.
const mountInfoSample = `22 28 0:21 / /proc rw,nosuid,nodev,noexec,relatime shared:12 - proc proc rw
25 28 0:23 / /run rw,nosuid,nodev shared:2 - tmpfs tmpfs rw,mode=755
252 25 0:44 / /run/csi/mount-root rw,relatime shared:139 - tmpfs tmpfs rw
266 252 0:52 / /run/csi/mount-root/nas/9a1f2c rw,relatime - nfs4 192.0.2.1:/ rw
270 28 0:52 / /data\040dir rw,relatime - nfs4 192.0.2.1:/ rw
broken line
`

// TestIsMountPointFromReader tests mountinfo parsing used by bind mount idempotency check
func TestIsMountPointFromReader(t *testing.T) {
	t.Run("Return true for existing mount point", func(t *testing.T) {
		for _, path := range []string{"/proc", "/run/csi/mount-root", "/run/csi/mount-root/nas/9a1f2c"} {
			isMount, err := isMountPointFromReader(strings.NewReader(mountInfoSample), path)
			if err != nil {
				t.Errorf("Expected success but got error: %v", err)
				continue
			}
			if !isMount {
				t.Errorf("Expected %s to be a mount point", path)
			}
		}
	})

	t.Run("Return false for non mount point", func(t *testing.T) {
		for _, path := range []string{"/data", "/run/csi", "/run/csi/mount-root/nas", "tmpfs"} {
			isMount, err := isMountPointFromReader(strings.NewReader(mountInfoSample), path)
			if err != nil {
				t.Errorf("Expected success but got error: %v", err)
				continue
			}
			if isMount {
				t.Errorf("Expected %s not to be a mount point", path)
			}
		}
	})

	t.Run("Handle octal escaped mount point", func(t *testing.T) {
		isMount, err := isMountPointFromReader(strings.NewReader(mountInfoSample), "/data dir")
		if err != nil {
			t.Errorf("Expected success but got error: %v", err)
			return
		}
		if !isMount {
			t.Error("Expected escaped mount point '/data dir' to be recognized")
		}
	})

	t.Run("Return false for empty mountinfo", func(t *testing.T) {
		isMount, err := isMountPointFromReader(strings.NewReader(""), "/data")
		if err != nil {
			t.Errorf("Expected success but got error: %v", err)
			return
		}
		if isMount {
			t.Error("Expected false for empty mountinfo")
		}
	})
}

// TestMountPointOccupant pins the diagnosis carried when refusing to stack:
// operators must be able to tell a stale publish of the same volume apart
// from someone else's mount without digging through the mount table inside
// the pod, and mountinfo's root field is exactly where the stale publish
// came from.
func TestMountPointOccupant(t *testing.T) {
	tests := []struct {
		name      string
		content   string
		path      string
		wantParts []string
		wantEmpty bool
	}{
		{
			name:      "Bind mount names its source and root",
			content:   "121 25 0:52 /data/old /workspace/data rw - nfs4 10.0.0.2:/share rw",
			path:      "/workspace/data",
			wantParts: []string{"mount ID 121", "nfs4", "10.0.0.2:/share", "/data/old"},
		},
		{
			name:      "Optional propagation fields do not shift the separator",
			content:   "121 25 0:52 / /workspace/data rw,relatime shared:61 master:1 - tmpfs tmpfs rw",
			path:      "/workspace/data",
			wantParts: []string{"mount ID 121", "tmpfs"},
		},
		{
			name:      "An unrelated path has no occupant",
			content:   "121 25 0:52 / /workspace/other rw - tmpfs tmpfs rw",
			path:      "/workspace/data",
			wantEmpty: true,
		},
		{
			name:      "A line without a separator degrades to the mount ID",
			content:   "121 25 0:52 / /workspace/data rw",
			path:      "/workspace/data",
			wantParts: []string{"mount ID 121"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mountPointOccupantFromReader(strings.NewReader(tt.content), tt.path)

			if tt.wantEmpty {
				if got != "" {
					t.Errorf("Expected no occupant, actual: %q", got)
				}
				return
			}
			for _, part := range tt.wantParts {
				if !strings.Contains(got, part) {
					t.Errorf("Expected the occupant to mention %q, actual: %q", part, got)
				}
			}
		})
	}
}

// TestUnescapeMountPath tests octal unescaping of mountinfo paths
func TestUnescapeMountPath(t *testing.T) {
	cases := []struct {
		input    string
		expected string
	}{
		{`/data`, `/data`},
		{`/data\040dir`, `/data dir`},
		{`/data\011tab`, "/data\ttab"},
		{`/data\012lf`, "/data\nlf"},
		{`/data\134back`, `/data\back`},
		{`/data\04`, `/data\04`}, // Incomplete escape sequences remain unchanged.
	}

	for _, c := range cases {
		if got := unescapeMountPath(c.input); got != c.expected {
			t.Errorf("unescapeMountPath(%q) = %q, expected %q", c.input, got, c.expected)
		}
	}
}

// TestMountInfoDescendsFrom pins the parent-ID graph walk: a descendant
// resolves back to the root, while a cycle, a self-parent, and an absent entry
// must all refuse the subtree claim.
func TestMountInfoDescendsFrom(t *testing.T) {
	entries := map[uint64]mountInfoEntry{
		2: {parentID: 1},
		3: {parentID: 2},
	}
	tests := []struct {
		name    string
		id      uint64
		rootID  uint64
		entries map[uint64]mountInfoEntry
		want    bool
	}{
		{name: "descendant chain reaches the root", id: 3, rootID: 1, entries: entries, want: true},
		{name: "entry is the root itself", id: 1, rootID: 1, entries: entries, want: true},
		{name: "missing entry refuses the claim", id: 9, rootID: 1, entries: entries, want: false},
		{
			name:   "cycle refuses the claim",
			id:     7,
			rootID: 1,
			entries: map[uint64]mountInfoEntry{
				7: {parentID: 8},
				8: {parentID: 7},
			},
			want: false,
		},
		{
			name:    "self-parent refuses the claim",
			id:      5,
			rootID:  1,
			entries: map[uint64]mountInfoEntry{5: {parentID: 5}},
			want:    false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := mountInfoDescendsFrom(tt.id, tt.rootID, tt.entries); got != tt.want {
				t.Fatalf("mountInfoDescendsFrom(%d, %d) = %v, want %v", tt.id, tt.rootID, got, tt.want)
			}
		})
	}
}
