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

package sidecarutils

import (
	"maps"

	corev1 "k8s.io/api/core/v1"
)

const (
	KEY_CSI_INJECTION_CONFIG            = "csi"
	KEY_CSI_CUSTOMFUSE_INJECTION_CONFIG = "csi-customfuse"
	KEY_TRAFFIC_PROXY_INJECTION_CONFIG  = "traffic-proxy"
	KEY_RUNTIME_INJECTION_CONFIG        = "agent-runtime"

	// SandboxInjectionConfigName is the default ConfigMap for injection templates.
	SandboxInjectionConfigName = "sandbox-injection-config"
	// SandboxInjectionUserConfigName is an optional ConfigMap whose matching keys override the defaults;
	// keys not present here continue to use SandboxInjectionConfigName.
	SandboxInjectionUserConfigName = "sandbox-injection-config-user"
)

// injectionConfigs preserves the two sources of sidecar injection templates.
// A nil source means its ConfigMap was not found; an empty, non-nil source
// means its ConfigMap was found but contained no data. Loaded maps are copied
// from the ConfigMaps, so callers do not share the client's cached data.
type injectionConfigs struct {
	Default map[string]string
	User    map[string]string
}

// Merged returns a new map in which user-provided keys override only matching
// defaults. An explicitly empty user value still overrides the default value.
// The result is always non-nil and does not alias either source map.
func (c injectionConfigs) Merged() map[string]string {
	merged := make(map[string]string, len(c.Default)+len(c.User))
	maps.Copy(merged, c.Default)
	maps.Copy(merged, c.User)
	return merged
}

type SidecarInjectConfig struct {
	// Configuration injection for the main container (by convention, one container is designated as the main container)
	// Injection configuration items for business-specified main containers, such as volumeMount, environment variables, etc. Format: corev1.Container
	MainContainer corev1.Container `json:"mainContainer"`
	// Support injection for multiple independent sidecar containers; CSI container plugins are all injected from this
	Sidecars []corev1.Container `json:"csiSidecar"`
	// Support injection for volume mount configurations
	Volumes []corev1.Volume `json:"volume"`

	// Annotations to be added to the pod.
	Annotations map[string]string `json:"annotations"`
	// Labels to be added to the pod.
	Labels map[string]string `json:"labels"`
	// InitContainers to be appended to the pod spec.
	InitContainers []corev1.Container `json:"initContainers"`
	// Containers to be appended to the pod spec.
	Containers []corev1.Container `json:"containers"`
}
