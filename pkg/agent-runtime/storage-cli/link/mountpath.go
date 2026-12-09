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
	"strings"

	"github.com/openkruise/agents/pkg/agent-runtime/mountpath"
)

// runtimeProtectedMountPaths extends the upstream policy with runtime-owned
// directories. Keep this additive list synchronized with the integrating runtime.
var runtimeProtectedMountPaths = []string{
	"/etc",
	"/usr",
	"/bin",
	"/sbin",
	"/lib",
	"/lib64",
	"/run",
	"/var/run",
	"/var/lib",
	"/var/spool",
	"/var/opt/sandbox/agent-token",
	"/root",
	"/boot",
	"/opt",
	"/proc",
	"/sys",
	"/dev",
	"/mnt/envd",
}

// ValidateUserMountPath validates a symlink destination, bind-mount destination,
// or original CSI TargetPath against runtime policy.
//
// Executable-search directories come from the actual process PATH, never from
// the request. Unsafe paths map to exit 64; unverifiable environments also fail
// closed but retain exit 1. The process environment is not modified.
func ValidateUserMountPath(pathValue string) error {
	protected := append([]string{os.Getenv("PATH")}, runtimeProtectedMountPaths...)
	return mountpath.Validate(pathValue, strings.Join(protected, string(os.PathListSeparator)))
}
