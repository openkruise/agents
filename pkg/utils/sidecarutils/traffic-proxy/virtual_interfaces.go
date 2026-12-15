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
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/openkruise/agents/pkg/utils"
)

const (
	AgentioInitContainerName           = "agentio-init"
	RerouteVirtualInterfacesAnnotation = "traffic.sidecar.agentio.kruise.io/reroute-virtual-interfaces"
	KubevirtInterfacesAnnotation       = "traffic.sidecar.agentio.kruise.io/kubevirt-interfaces"
)

var invalidInterfaceChar = regexp.MustCompile(`[[:space:]/:\x00]`)

// ApplyVirtualInterfaces configures the traffic-proxy template's init container
// to treat traffic arriving from the selected virtual interfaces as outbound.
func ApplyVirtualInterfaces(annotations map[string]string, initContainers []corev1.Container) error {
	// An explicitly empty reroute annotation takes precedence over kubevirt.
	key := RerouteVirtualInterfacesAnnotation
	interfaces, ok := annotations[key]
	if !ok {
		key = KubevirtInterfacesAnnotation
		interfaces, ok = annotations[key]
	}
	if !ok {
		return nil
	}

	init := utils.FindContainer(AgentioInitContainerName, initContainers)
	if init == nil {
		return nil
	}
	// Agentio skips empty entries. Linux reserves one of IFNAMSIZ's 16 bytes for NUL.
	for name := range strings.SplitSeq(interfaces, ",") {
		if name == "" {
			continue
		}
		if len(name) > 15 || name == "." || name == ".." || invalidInterfaceChar.MatchString(name) {
			return fmt.Errorf("%s: invalid virtual interface name %q", key, name)
		}
	}

	if i := slices.Index(init.Args, "-k"); i >= 0 && i+1 < len(init.Args) {
		init.Args[i+1] = interfaces
	} else {
		init.Args = append(init.Args, "-k", interfaces)
	}
	return nil
}
