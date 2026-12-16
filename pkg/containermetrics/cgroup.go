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

package containermetrics

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/prometheus/procfs"
)

const (
	cgroupV1 = "cgroup"
	cgroupV2 = "cgroup2"
)

var mountPathUnescaper = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\")

func cgroupDirectory(groups []procfs.Cgroup, mounts []*procfs.MountInfo, controller string) (string, string, error) {
	var unifiedPath string
	for _, group := range groups {
		if slices.Contains(group.Controllers, controller) {
			directory, err := resolveMount(group.Path, mounts, cgroupV1, controller)
			return directory, cgroupV1, err
		}
		if group.HierarchyID == 0 {
			unifiedPath = group.Path
		}
	}
	if unifiedPath == "" {
		return "", "", fmt.Errorf("no cgroup membership for %s", controller)
	}
	directory, err := resolveMount(unifiedPath, mounts, cgroupV2, controller)
	return directory, cgroupV2, err
}

func resolveMount(group string, mounts []*procfs.MountInfo, version, controller string) (string, error) {
	if !filepath.IsAbs(group) || filepath.Clean(group) != group {
		return "", fmt.Errorf("invalid cgroup membership path %q", group)
	}
	var directory string
	longestRoot := 0
	for _, mount := range mounts {
		if mount.FSType != version {
			continue
		}
		if version == cgroupV1 {
			if _, hasController := mount.SuperOptions[controller]; !hasController {
				continue
			}
		}
		root := mountPathUnescaper.Replace(mount.Root)
		if len(root) <= longestRoot {
			continue
		}
		// Match whole path components. The membership path is already absolute
		// and clean, so a matching mount root cannot contain ".." components.
		relative, matches := strings.CutPrefix(group, root)
		if !matches || (root != "/" && relative != "" && relative[0] != '/') {
			continue
		}
		directory = filepath.Join(mountPathUnescaper.Replace(mount.MountPoint), strings.TrimPrefix(relative, "/"))
		longestRoot = len(root)
	}
	if directory == "" {
		return "", fmt.Errorf("no mount for %s cgroup %q", controller, group)
	}
	if group != "/" {
		return directory, nil
	}

	// A private cgroup namespace can also report "/". These files are present
	// only below the hierarchy root in v2, and only at the root in v1.
	if version == cgroupV2 {
		if _, err := os.Stat(filepath.Join(directory, "cgroup.type")); err != nil {
			return "", fmt.Errorf("identify non-root %s cgroup: %w", controller, err)
		}
		return directory, nil
	}
	_, err := os.Stat(filepath.Join(directory, "cgroup.sane_behavior"))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return directory, nil
	case err == nil:
		return "", fmt.Errorf("%s membership is the root cgroup", controller)
	default:
		return "", fmt.Errorf("identify non-root %s cgroup: %w", controller, err)
	}
}

func readUint(file string) (uint64, error) {
	data, err := os.ReadFile(file) // #nosec G304 -- fixed statistic filename under a cgroup directory resolved from procfs
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
}

func readStats(file string) (map[string]string, error) {
	data, err := os.ReadFile(file) // #nosec G304 -- fixed statistic filename under a cgroup directory resolved from procfs
	if err != nil {
		return nil, err
	}

	values := make(map[string]string)
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 {
			values[fields[0]] = fields[1]
		}
	}
	return values, nil
}

func statValue(values map[string]string, key string) (uint64, error) {
	value, found := values[key]
	if !found {
		return 0, fmt.Errorf("missing cgroup statistic %q", key)
	}
	result, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse cgroup statistic %q: %w", key, err)
	}
	return result, nil
}
