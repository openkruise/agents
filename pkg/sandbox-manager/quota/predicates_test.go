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
	"testing"

	quotaspec "github.com/openkruise/agents/pkg/sandbox-manager/quota/spec"
	"github.com/openkruise/agents/pkg/sandboxresource"

	"github.com/stretchr/testify/assert"
)

func TestFootprintFromResourcesUsesLimits(t *testing.T) {
	tests := []struct {
		name string
		in   []sandboxresource.ResourceUnit
		want map[quotaspec.QuotaDimension]int64
	}{
		{
			name: "uses limits not requests",
			in: []sandboxresource.ResourceUnit{{
				Requests: sandboxresource.ResourceAmounts{CPUMilli: 500, MemoryBytes: 512 << 20},
				Limits:   sandboxresource.ResourceAmounts{CPUMilli: 1500, MemoryBytes: 1537 << 20},
			}},
			want: map[quotaspec.QuotaDimension]int64{
				quotaspec.DimLimitsCPU:    1500,
				quotaspec.DimLimitsMemory: 1537,
			},
		},
		{
			name: "round each memory limit before summing",
			in: []sandboxresource.ResourceUnit{
				{Limits: sandboxresource.ResourceAmounts{CPUMilli: 400, MemoryBytes: 513 << 19}},
				{Limits: sandboxresource.ResourceAmounts{CPUMilli: 600, MemoryBytes: 513 << 19}},
				{Requests: sandboxresource.ResourceAmounts{CPUMilli: 200, MemoryBytes: 1 << 30}},
			},
			want: map[quotaspec.QuotaDimension]int64{
				quotaspec.DimLimitsCPU:    1000,
				quotaspec.DimLimitsMemory: 514,
			},
		},
		{
			name: "aggregate CPU limit cannot wrap negative",
			in: []sandboxresource.ResourceUnit{
				{Limits: sandboxresource.ResourceAmounts{CPUMilli: math.MaxInt64}},
				{Limits: sandboxresource.ResourceAmounts{CPUMilli: 1000}},
			},
			want: map[quotaspec.QuotaDimension]int64{
				quotaspec.DimLimitsCPU:    math.MaxInt64,
				quotaspec.DimLimitsMemory: 0,
			},
		},
		{
			name: "missing limits produce zeros",
			in:   []sandboxresource.ResourceUnit{},
			want: map[quotaspec.QuotaDimension]int64{
				quotaspec.DimLimitsCPU:    0,
				quotaspec.DimLimitsMemory: 0,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, FootprintFromResources(tt.in))
		})
	}
}
