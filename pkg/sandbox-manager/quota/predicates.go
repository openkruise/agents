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

package quota

import (
	"math"

	quotaspec "github.com/openkruise/agents/pkg/sandbox-manager/quota/spec"
	"github.com/openkruise/agents/pkg/sandboxresource"
)

// FootprintFromResources counts only limits. Round each unit's memory up
// before summing so admission and reconciliation charge the same amount.
func FootprintFromResources(resources []sandboxresource.ResourceUnit) map[quotaspec.QuotaDimension]int64 {
	var cpuMilli, memoryMiB int64
	for _, unit := range resources {
		cpuMilli += min(unit.Limits.CPUMilli, math.MaxInt64-cpuMilli)
		if n := unit.Limits.MemoryBytes; n > 0 {
			memoryMiB += 1 + (n-1)/(1<<20)
		}
	}
	return map[quotaspec.QuotaDimension]int64{
		quotaspec.DimLimitsCPU:    cpuMilli,
		quotaspec.DimLimitsMemory: memoryMiB,
	}
}
