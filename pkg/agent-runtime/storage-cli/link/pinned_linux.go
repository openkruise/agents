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
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// pinnedDirFlags only provides an anchor for the *at calls: O_PATH needs just
// search permission, matching the string-path resolution it replaces.
const pinnedDirFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC

// pathMax is the kernel's length limit on path strings (including the
// trailing NUL).
const pathMax = unix.PathMax

// renderedPath returns the kernel-reported real path of the pinned directory.
func renderedPath(fd int) (string, error) {
	return os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
}
