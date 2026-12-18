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

package trafficproxy

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

const (
	DinDAnnotation                     = "traffic.sidecar.agentio.kruise.io/dind"
	AgentioInitContainerName           = "agentio-init"
	RerouteVirtualInterfacesAnnotation = "traffic.sidecar.agentio.kruise.io/reroute-virtual-interfaces"
)

var invalidInterfaceChar = regexp.MustCompile(`[[:space:]/:\x00]`)

// ApplyVirtualInterfaces sets Agentio's network initialization environment on
// the separate agentio-init container or the all-in-one runtime.
func ApplyVirtualInterfaces(annotations map[string]string, container *corev1.Container) error {
	var dind bool
	if value, ok := annotations[DinDAnnotation]; ok {
		var err error
		dind, err = strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("%s: %w", DinDAnnotation, err)
		}
	}

	interfaces, ok := annotations[RerouteVirtualInterfacesAnnotation]
	if !ok {
		if !dind {
			return nil
		}
		interfaces = "docker0,br-*"
	}

	if dind && strings.Trim(interfaces, ",") == "" {
		return fmt.Errorf("%s: DinD requires at least one virtual interface", RerouteVirtualInterfacesAnnotation)
	}

	// Agentio skips empty entries. Linux reserves one of IFNAMSIZ's 16 bytes for NUL.
	for name := range strings.SplitSeq(interfaces, ",") {
		if name == "" {
			continue
		}
		if len(name) > 15 || name == "." || name == ".." || invalidInterfaceChar.MatchString(name) {
			return fmt.Errorf("%s: invalid virtual interface name %q", RerouteVirtualInterfacesAnnotation, name)
		}
	}

	setEnv := func(name, value string) {
		env := corev1.EnvVar{Name: name, Value: value}
		for i := range container.Env {
			if container.Env[i].Name == name {
				container.Env[i] = env
				return
			}
		}
		container.Env = append(container.Env, env)
	}
	setEnv("AGENTIO_REROUTE_VIRTUAL_INTERFACES", interfaces)
	if dind {
		setEnv("AGENTIO_NATIVE_NFTABLES", "true")
		setEnv("AGENTIO_PRESERVE_VIRTUAL_INTERFACE_LOCAL_TRAFFIC", "true")
	}
	return nil
}
