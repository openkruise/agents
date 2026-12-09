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
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type MockMountReader struct {
	lines []string
	err   error
}

func (m *MockMountReader) ReadMounts() ([]string, error) {
	return m.lines, m.err
}

// TestFindMountPathByName tests the findMountPathByName function
func TestFindMountPathByNameWithReader(t *testing.T) {

	t.Run("Successfully find mount path", func(t *testing.T) {
		mockReader := &MockMountReader{
			lines: []string{
				"/dev/sda1 / ext4 rw,relatime 0 0",
				"/dev/sda2 /run/csi/mount-root ext4 rw,relatime 0 0",
				"/dev/sda3 /home ext4 rw,relatime 0 0",
			},
			err: nil,
		}

		result, err := findMountPathByNameWithReader(mockReader, "mount-root")
		if err != nil {
			t.Errorf("Expected no error, but got: %v", err)
			return
		}

		expected := "/run/csi/mount-root"
		if result != expected {
			t.Errorf("Expected result: %s, but got: %s", expected, result)
		}
	})

	t.Run("Mount path not found", func(t *testing.T) {
		mockReader := &MockMountReader{
			lines: []string{
				"/dev/sda1 / ext4 rw,relatime 0 0",
				"/dev/sda3 /home ext4 rw,relatime 0 0",
			},
			err: nil,
		}

		result, err := findMountPathByNameWithReader(mockReader, "nonexistent_mount")
		if err == nil {
			t.Error("Expected error when mount path not found, but got nil")
			return
		}

		expectedMsg := `mount point named "nonexistent_mount" not found`
		if err.Error() != expectedMsg {
			t.Errorf("Expected error message: %s, but got: %s", expectedMsg, err.Error())
		}

		if result != "" {
			t.Errorf("Expected empty result when mount not found, but got: %s", result)
		}
	})

	t.Run("Reader returns error", func(t *testing.T) {
		mockReader := &MockMountReader{
			lines: nil,
			err:   fmt.Errorf("failed to read mounts"),
		}

		result, err := findMountPathByNameWithReader(mockReader, "any_mount")
		if err == nil {
			t.Error("Expected error when reader fails, but got nil")
			return
		}

		if err.Error() != "failed to read mounts" {
			t.Errorf("Expected error from reader, but got: %v", err)
		}

		if result != "" {
			t.Errorf("Expected empty result when reader fails, but got: %s", result)
		}
	})
}

func TestMountRootDiscoveryUsesExactNames(t *testing.T) {
	tests := []struct {
		name, record, mountName, want string
		wantErr                       bool
	}{
		{name: "exact name", record: "tmpfs /run/csi/mount-root tmpfs rw 0 0", mountName: "mount-root", want: "/run/csi/mount-root"},
		{name: "substring rejected", record: "tmpfs /tmp/fake-mount-root tmpfs rw 0 0", mountName: "mount-root", wantErr: true},
		{name: "child rejected", record: "tmpfs /run/csi/mount-root/nas tmpfs rw 0 0", mountName: "mount-root", wantErr: true},
		{name: "escaped parent", record: `tmpfs /run/csi\040data/mount-root tmpfs rw 0 0`, mountName: "mount-root", want: "/run/csi data/mount-root"},
		{name: "invalid name", mountName: "../mount-root", wantErr: true},
		{name: "empty name", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := findMountPathByNameWithReader(&MockMountReader{lines: []string{tt.record}}, tt.mountName)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("discovery = %q, %v; want %q, wantErr %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

// TestRunNodePublishVolumeSanitizesDriverOutput confirms the runner retains
// a machine-readable gRPC status for callers while refusing to surface
// untrusted driver diagnostic text, which may echo credentials or whole
// requests.
func TestRunNodePublishVolumeSanitizesDriverOutput(t *testing.T) {
	const private = "example-private-driver-output"
	for _, rpcErr := range []error{status.Error(codes.PermissionDenied, private), fmt.Errorf("%s", private)} {
		withClientFactory(t, func(socketPath string) (csi.NodeClient, io.Closer, error) {
			return &fakeNodeClient{resp: &csi.NodePublishVolumeResponse{}, err: rpcErr}, &nopCloser{}, nil
		})
		runErr := RunNodePublishVolume(context.Background(), "fake.csi.example.com", &csi.NodePublishVolumeRequest{})
		if runErr == nil {
			t.Fatal("expected RPC error to be propagated")
		}
		if strings.Contains(runErr.Error(), private) {
			t.Fatal("untrusted driver output was exposed")
		}
		if got, want := status.Code(runErr), status.Code(rpcErr); got != want {
			t.Fatalf("status code %q was lost: got %q", want, got)
		}
	}
}

// TestCheckMountPathExists tests the checkMountPathExists function
func TestCheckMountPathExists(t *testing.T) {
	// Create a temporary directory for testing
	tempDir := t.TempDir()

	t.Run("Directory exists", func(t *testing.T) {
		// Test an existing directory
		existingDir := filepath.Join(tempDir, "existing_dir")
		err := os.Mkdir(existingDir, 0755)
		if err != nil {
			t.Fatalf("Failed to create test directory: %v", err)
		}

		result := checkMountPathExists(existingDir)
		if !result {
			t.Errorf("Expected directory %s to exist, but checkMountPathExists returned false", existingDir)
		}
	})

	t.Run("Directory does not exist", func(t *testing.T) {
		// Test a non-existent directory
		nonexistentDir := filepath.Join(tempDir, "nonexistent_dir")
		result := checkMountPathExists(nonexistentDir)
		if result {
			t.Errorf("Expected directory %s to not exist, but checkMountPathExists returned true", nonexistentDir)
		}
	})

	t.Run("Path is a file, not directory", func(t *testing.T) {
		// Test a file path (not a directory)
		filePath := filepath.Join(tempDir, "test_file.txt")
		err := os.WriteFile(filePath, []byte("test content"), 0644)
		if err != nil {
			t.Fatalf("Failed to create test file: %v", err)
		}

		result := checkMountPathExists(filePath)
		if result {
			t.Errorf("Expected file path %s to not be treated as directory, but checkMountPathExists returned true", filePath)
		}
	})

	t.Run("Path with a parent escape is refused", func(t *testing.T) {
		result := checkMountPathExists(tempDir + string(filepath.Separator) + "..")
		if result {
			t.Errorf("Expected path with a parent escape to be refused, but checkMountPathExists returned true")
		}
	})
}

// TestFoundValidMountPath requires discovery to fail when no named mount exists.
func TestFoundValidMountPath(t *testing.T) {
	// Missing procfs or a missing mount root must fail without a command fallback.
	t.Run("Test foundValidMountPath with non-existent mount", func(t *testing.T) {
		// Test searching for a mount point that doesn't exist
		_, err := FoundValidMountPath("nonexistent_mount")
		if err == nil {
			t.Error("Expected error when mount point doesn't exist, but got nil")
		}
	})
}
