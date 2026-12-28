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

package sandboxcr

import (
	"math"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

func templateResources(template *corev1.PodTemplateSpec) []infra.ResourceUnit {
	if template == nil {
		return nil
	}
	units := make([]infra.ResourceUnit, len(template.Spec.Containers))
	for i := range template.Spec.Containers {
		container := &template.Spec.Containers[i]
		units[i] = infra.ResourceUnit{
			Name:     container.Name,
			Requests: templateAmounts(container.Resources.Requests),
			Limits:   templateAmounts(container.Resources.Limits),
		}
	}
	return units
}

func templateAmounts(resources corev1.ResourceList) infra.ResourceAmounts {
	return infra.ResourceAmounts{
		CPUMilli:    templateAmount(resources.Cpu(), resource.Milli),
		MemoryBytes: templateAmount(resources.Memory(), 0),
		DiskBytes:   templateAmount(resources.StorageEphemeral(), 0),
	}
}

// ScaledValue rounds up to the requested unit but can overflow int64.
func templateAmount(q *resource.Quantity, scale resource.Scale) int64 {
	if q.Cmp(*resource.NewScaledQuantity(math.MaxInt64, scale)) >= 0 {
		return math.MaxInt64
	}
	return q.ScaledValue(scale)
}
