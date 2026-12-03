//go:build !linux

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
	"fmt"
	"runtime"
)

// CreateBindMount reports unsupported platforms while keeping development builds
// portable. Actual bind-mount operations require Linux.
func CreateBindMount(target, link string) error {
	return fmt.Errorf("%w: bind mount is only supported on linux, current platform: %s, target: %s, link: %s",
		ErrBindMountPermanentFailure, runtime.GOOS, target, link)
}
