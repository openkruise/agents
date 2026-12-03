//go:build darwin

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
	"bytes"
	"unsafe"

	"golang.org/x/sys/unix"
)

// pinnedDirFlags: darwin has no O_PATH, so directories are opened read-only
// as anchors for the *at calls. darwin is only for local development and
// testing; the real runtime is Linux.
const pinnedDirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC

// pathMax is darwin's PATH_MAX (including the trailing NUL).
const pathMax = 1024

// renderedPath returns the kernel-reported real path of the pinned directory
// via F_GETPATH.
func renderedPath(fd int) (string, error) {
	buf := make([]byte, pathMax)
	// #nosec G103 -- darwin exposes F_GETPATH only through the raw fcntl syscall;
	// the buffer is pathMax-sized and never escapes this function.
	_, _, errno := unix.Syscall(unix.SYS_FCNTL, uintptr(fd), uintptr(unix.F_GETPATH), uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return "", errno
	}
	if n := bytes.IndexByte(buf, 0); n >= 0 {
		buf = buf[:n]
	}
	return string(buf), nil
}
