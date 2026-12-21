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
	"bufio"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/openkruise/agents/pkg/utils/logs"
)

// MountReader provides Linux mount-table records for discovery and testing.
type MountReader interface {
	ReadMounts() ([]string, error)
}

// SystemMountReader reads mount records visible to the current process.
type SystemMountReader struct{}

func (r *SystemMountReader) ReadMounts() ([]string, error) {
	file, err := os.Open("/proc/self/mounts")
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var lines []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines, scanner.Err()
}

func findMountPathByNameWithReader(reader MountReader, mountName string) (string, error) {
	if mountName == "" || filepath.Base(mountName) != mountName || mountName == "." || mountName == ".." {
		return "", fmt.Errorf("mount name must be a single directory name")
	}
	lines, err := reader.ReadMounts()
	if err != nil {
		return "", err
	}

	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			// Linux escapes whitespace and backslashes in mount-table paths.
			mountPoint := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(fields[1])
			if filepath.IsAbs(mountPoint) && filepath.Base(mountPoint) == mountName {
				return mountPoint, nil
			}
		}
	}

	return "", fmt.Errorf("mount point named %q not found", mountName)
}

// FoundValidMountPath locates an accessible mount root in the current namespace.
// Discovery fails closed rather than executing a program selected through PATH.
func FoundValidMountPath(mountName string) (string, error) {
	reader := &SystemMountReader{}
	mountPath, err := findMountPathByNameWithReader(reader, mountName)
	if err != nil {
		return "", fmt.Errorf("failed to discover mount root: %w", err)
	}
	if !checkMountPathExists(mountPath) {
		return "", fmt.Errorf("mount root %q is not an accessible directory", mountPath)
	}
	// mountPath originates in kernel mount-table records; strip line
	// delimiters so a crafted mount point cannot forge log lines.
	log.Printf("Found mount root %q", logs.SanitizeValue(mountPath))
	return mountPath, nil
}

func checkMountPathExists(path string) bool {
	// path originates in kernel mount-table records; keep parent escapes out
	// of the stat below.
	if strings.Contains(path, "..") {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
