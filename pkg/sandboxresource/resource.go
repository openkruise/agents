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

// Package sandboxresource defines resource units and per-attempt admission.
package sandboxresource

import (
	"context"
	"time"
)

// ResourceUnit describes an independently sized part of a template or sandbox.
// Name is optional. Requests and limits may be specified independently.
type ResourceUnit struct {
	Name     string
	Requests ResourceAmounts
	Limits   ResourceAmounts
}

// ResourceAmounts holds non-negative resource quantities. Zero means unspecified.
type ResourceAmounts struct {
	CPUMilli    int64
	MemoryBytes int64
	DiskBytes   int64
}

// SandboxAdmission reserves capacity for one attempt. Acquire, persistence
// and Release use the same quota allocation ID.
type SandboxAdmission struct {
	Acquire func(ctx context.Context, allocationID string, resources []ResourceUnit) error
	Release func(ctx context.Context, allocationID string) error
}

// AdmissionReleaseTimeout bounds quota release after a failed attempt or an accepted delete.
const AdmissionReleaseTimeout = 250 * time.Millisecond
