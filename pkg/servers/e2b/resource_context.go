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

package e2b

import (
	"fmt"
	"slices"
	"strings"

	"github.com/openkruise/agents/pkg/servers/web"
)

func withSandboxResourceContext(apiErr *web.ApiError, sandbox interface{ GetResourceName() string }) *web.ApiError {
	if apiErr == nil || sandbox == nil {
		return apiErr
	}
	return withSandboxResourceName(apiErr, sandbox.GetResourceName())
}

func withSandboxResourceName(apiErr *web.ApiError, name string) *web.ApiError {
	if name == "" {
		return apiErr
	}
	resource := "sandboxResource=" + name
	// Match whole "; "-delimited segments so a longer resource name cannot
	// look like it already contains a shorter one.
	if slices.Contains(strings.Split(apiErr.Message, "; "), resource) {
		return apiErr
	}
	if apiErr.Message == "" {
		apiErr.Message = resource
	} else {
		apiErr.Message = fmt.Sprintf("%s; %s", apiErr.Message, resource)
	}
	return apiErr
}
