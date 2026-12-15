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
	"fmt"
	"strings"
	"time"

	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

// CloneAttemptMetrics is the implementation-level recording of one clone
// attempt.
type CloneAttemptMetrics struct {
	Retries         int
	Wait            time.Duration
	GetTemplate     time.Duration
	CreateSandbox   time.Duration
	WaitReady       time.Duration
	InitRuntime     time.Duration
	SecurityToken   time.Duration
	TrafficToken    time.Duration
	CSIMount        time.Duration
	Total           time.Duration
	LastError       error
	CreationResults []infra.SandboxCreationResult
}

// Merge accumulates per-attempt durations from src into m. Retries and
// LastError are maintained by the outer retry loop, not derived from per-attempt
// metrics, so they are intentionally not summed here.
func (m *CloneAttemptMetrics) Merge(src CloneAttemptMetrics) {
	m.Wait += src.Wait
	m.GetTemplate += src.GetTemplate
	m.CreateSandbox += src.CreateSandbox
	m.WaitReady += src.WaitReady
	m.InitRuntime += src.InitRuntime
	m.SecurityToken += src.SecurityToken
	m.TrafficToken += src.TrafficToken
	m.CSIMount += src.CSIMount
	m.Total += src.Total
	m.CreationResults = append(m.CreationResults, src.CreationResults...)
}

// Summary converts the attempt metrics into the neutral clone result. The
// per-stage timing breakdown stays implementation-local.
func (m *CloneAttemptMetrics) Summary() infra.CloneMetrics {
	return infra.CloneMetrics{
		Total:           m.Total,
		CreationResults: m.CreationResults,
	}
}

// String implements fmt.Stringer with control characters sanitized.
func (m *CloneAttemptMetrics) String() string {
	var lastErrStr string
	if m.LastError != nil {
		lastErrStr = sanitizeErrorMessage(m.LastError)
	}
	return fmt.Sprintf("CloneMetrics{Retries: %d, Wait: %v, GetTemplate: %v, CreateSandbox: %v, WaitReady: %v, InitRuntime: %v, SecurityToken: %v, TrafficToken: %v, CSIMount: %v, Total: %v, LastError: %v}",
		m.Retries, m.Wait, m.GetTemplate, m.CreateSandbox, m.WaitReady, m.InitRuntime, m.SecurityToken, m.TrafficToken, m.CSIMount, m.Total, lastErrStr)
}

func sanitizeErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	replacer := strings.NewReplacer("\n", " ", "\r", " ", "\t", " ")
	return replacer.Replace(err.Error())
}
