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

	sandboxmanager "github.com/openkruise/agents/pkg/sandbox-manager"
	"github.com/openkruise/agents/pkg/servers/web"
)

func withSandboxResourceContext(apiErr *web.ApiError, sandbox *sandboxmanager.SandboxView) *web.ApiError {
	if sandbox == nil {
		return apiErr
	}
	return appendSandboxResource(apiErr, sandbox.GetNamespace(), sandbox.GetName())
}

func appendSandboxResource(apiErr *web.ApiError, namespace, name string) *web.ApiError {
	if apiErr == nil {
		return nil
	}
	resource := fmt.Sprintf("sandboxResource=%s/%s", namespace, name)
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
