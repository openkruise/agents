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

package storage

import (
	"strings"
	"testing"
)

// TestSystemMountReaderListsProcMounts exercises the real procfs-backed reader
// on Linux, where /proc/self/mounts is always populated.
func TestSystemMountReaderListsProcMounts(t *testing.T) {
	lines, err := (&SystemMountReader{}).ReadMounts()
	if err != nil {
		t.Fatalf("Failed to read /proc/self/mounts: %v", err)
	}
	if len(lines) == 0 {
		t.Fatal("Expected mount records from /proc/self/mounts, got none")
	}
}

// TestFoundValidMountPathDiscoversProcMount drives the full success path of
// FoundValidMountPath through the real mount table: the /proc mount is present
// on every Linux host, so discovery must return its mount point.
func TestFoundValidMountPathDiscoversProcMount(t *testing.T) {
	lines, err := (&SystemMountReader{}).ReadMounts()
	if err != nil {
		t.Skipf("Skipping discovery test: /proc/self/mounts is unavailable: %v", err)
	}
	procMountPoint := ""
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == "/proc" {
			procMountPoint = fields[1]
			break
		}
	}
	if procMountPoint == "" {
		t.Skip("Skipping discovery test: no /proc mount record on this host")
	}

	got, err := FoundValidMountPath("proc")
	if err != nil {
		t.Fatalf("Expected the /proc mount root to be discovered, got: %v", err)
	}
	if got != procMountPoint {
		t.Fatalf("Unexpected mount root: got %q, want %q", got, procMountPoint)
	}
}
