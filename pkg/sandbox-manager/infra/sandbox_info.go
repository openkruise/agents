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

package infra

import "time"

// SandboxInfo contains the business values of one backend observation.
type SandboxInfo struct {
	// ID is the opaque public Sandbox ID. Its contract requires global uniqueness
	// and immutability from first publication.
	ID string
	// Namespace is the backend's tenant scope. OpenKruise uses the Kubernetes namespace.
	Namespace string
	// Name is the backend instance name within Namespace.
	Name string
	// State is a value from pkg/sandboxstate.
	State string
	// Reason is the backend's diagnostic detail for State, if available.
	Reason string
	// IP is the observed instance IP, if available.
	IP string
	// Template is the name of the template used to deliver the instance.
	Template string
	// Resource describes the instance's CPU, memory, and disk.
	Resource SandboxResource
	// ShutdownTime is the reclaim deadline. Zero means no shutdown deadline.
	ShutdownTime time.Time
	// PauseTime is the auto-pause deadline. Zero means no auto-pause deadline.
	PauseTime time.Time
	// ClaimTime is the parsed delivery time. Zero means that time is unavailable.
	ClaimTime time.Time
	// Metadata carries the backend's public, user-visible key/value data for
	// this observation. Internal keys are omitted and no protocol wire fields
	// are included; API layers map it to their own response models and add
	// protocol-specific entries.
	Metadata map[string]string
	// PausedRetention is the raw persisted setting, such as "30m" or "forever".
	// An empty value means the setting is unset.
	PausedRetention string
	// Lifecycle contains the effective retention and lifecycle policy.
	Lifecycle LifecycleObservation
	// OpenKruise contains backend-specific results and is nil for other backends.
	OpenKruise *OpenKruiseSandboxInfo
}

// SandboxCredentials carries sensitive values from an authorized observation.
type SandboxCredentials struct {
	// RuntimeAccessToken is sensitive and must not be logged.
	RuntimeAccessToken string
	// TrafficAccessToken is transient; it is set only on an issuance result.
	TrafficAccessToken           string
	TrafficAccessTokenExpiration string
}

// OpenKruiseSandboxInfo carries persisted OpenKruise-specific results.
type OpenKruiseSandboxInfo struct {
	ReturnSandboxIP bool
	ClaimMethod     string
}
