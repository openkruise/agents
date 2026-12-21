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
	ID           string
	Group        string
	Name         string
	State        string
	Reason       string
	IP           string
	Template     string
	Resource     SandboxResource
	ShutdownTime time.Time
	PauseTime    time.Time
	ClaimTime    time.Time
	// Metadata carries the backend's public, user-visible key/value data for
	// this observation. Internal keys are omitted and no protocol wire fields
	// are included; API layers map it to their own response models and add
	// protocol-specific entries.
	Metadata        map[string]string
	PausedRetention string
	OpenKruise      *OpenKruiseSandboxInfo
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
