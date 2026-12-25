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
	"sync"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/openkruise/agents/pkg/lifecycle/claim"
)

const (
	fallbackReasonRVExpectation = "rv_expectation_unsatisfied"
	fallbackReasonCacheLagging  = "cache_lagging_behind_route"
)

var sandboxFallbackTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name:        "sandbox_get_claimed_fallback_total",
		Help:        "Number of GetClaimedSandbox fallbacks to APIReader, broken down by reason.",
		ConstLabels: prometheus.Labels{"source": "e2b"},
	},
	[]string{"namespace", "reason"},
)

var quotaSourceEventDropTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "sandboxcr_quota_source_event_drop_total",
		Help: "Total number of quota source sandbox events dropped by reason.",
	},
	[]string{"reason"},
)

var (
	// --- Claim metrics ---

	// sandboxClaimCreationResponses is the legacy claim request counter.
	// Deprecated: exposed only when the compatibility switch is enabled; it counts requests,
	// unlike the instance-level sandbox_claim_total.
	sandboxClaimCreationResponses = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "sandbox_claim_creation_responses",
			Help: "Deprecated request-level claim results: one final result per sandbox-manager Claim call, " +
				"including failures before any sandbox is bound (invalid parameters, missing template, admission, lock conflicts). " +
				"Use sandbox_claim_total for bound instance claim processes",
			ConstLabels: prometheus.Labels{"source": "e2b"},
		},
		[]string{"namespace", "result"}, // "success" or "failure"
	)

	// sandboxClaimDuration records the wall-clock duration of each bound instance claim process.
	sandboxClaimDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name: "sandbox_claim_duration_seconds",
			Help: "Wall-clock duration in seconds of each instance claim process run by sandbox-manager, " +
				"from attempt start to the end of post-claim processing, for both success and failure. " +
				"type=hot-start: a pooled sandbox is claimed, including one still creating; " +
				"type=cold-start: a new sandbox is created and claimed because the pool is short. " +
				"Failures before any sandbox is bound are not observed",
			ConstLabels: prometheus.Labels{"source": "e2b"},
			Buckets:     append(prometheus.ExponentialBuckets(0.01, 2, 16), 600, 1200),
		},
		[]string{"namespace", "result", "type"},
	)

	// sandboxClaimTotal counts bound instance claim processes by result and claim method.
	sandboxClaimTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "sandbox_claim_total",
			Help: "Total number of instance claim processes run by sandbox-manager, counted once per actual binding result; " +
				"batch claims and retries count each actual binding result. " +
				"type=hot-start: a pooled sandbox is claimed, including one still creating; " +
				"type=cold-start: a new sandbox is created and claimed because the pool is short. " +
				"result=failure means post-claim processing failed after binding; " +
				"failures before any sandbox is bound (invalid parameters, missing template, admission, lock conflicts) are not counted. " +
				"Attribution is exclusive and counts may be summed across source",
			ConstLabels: prometheus.Labels{"source": "e2b"},
		},
		[]string{"namespace", "result", "type"},
	)

	// sandboxClaimRetries tracks the number of retries per claim operation
	sandboxClaimRetries = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:        "sandbox_claim_retries",
			Help:        "Number of retries per claim operation",
			ConstLabels: prometheus.Labels{"source": "e2b"},
			Buckets:     prometheus.LinearBuckets(0, 1, 11), // 0 to 10 bigger step for retries
		},
		[]string{"namespace"},
	)

	// sandboxCreateTotal counts newly created instances observed Ready or Failed before readiness.
	sandboxCreateTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "sandbox_create_total",
			Help: "Total number of new sandbox instances created by sandbox-manager, counted once per sandbox UID; " +
				"covers Claim cold-start on pool shortage and Clone. " +
				"result=success on first Ready, result=failure when Failed is observed before first Ready. " +
				"Claiming an existing pooled sandbox, Resume, repeated Ready and pod rebuilds are not counted, " +
				"and delivery failures after Ready do not revoke success. Attribution is exclusive and counts may be summed across source",
			ConstLabels: prometheus.Labels{"source": "e2b"},
		},
		[]string{"namespace", "result"},
	)

	// sandboxCreateDuration records only trusted creation-to-first-Ready durations of successful creations.
	sandboxCreateDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name: "sandbox_create_duration_seconds",
			Help: "Duration in seconds from creationTimestamp to first Ready of new sandboxes created by sandbox-manager " +
				"(Claim cold-start and Clone); recorded only for successful creations with trusted timestamps, " +
				"not API call latency",
			ConstLabels: prometheus.Labels{"source": "e2b"},
			Buckets:     prometheus.ExponentialBuckets(0.02, 2, 12),
		},
		[]string{"namespace"},
	)

	// --- Clone metrics ---

	// SandboxCloneDuration tracks the total clone operation duration
	sandboxCloneDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:        "sandbox_clone_duration_seconds",
			Help:        "Total clone operation duration in seconds",
			ConstLabels: prometheus.Labels{"source": "e2b"},
			Buckets:     prometheus.ExponentialBuckets(0.02, 2, 12), // 20ms -> ~41s
		},
		[]string{"namespace"},
	)

	// SandboxCloneTotal tracks total clone operations by result
	sandboxCloneTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "sandbox_clone_total",
			Help:        "Total number of clone operations",
			ConstLabels: prometheus.Labels{"source": "e2b"},
		},
		[]string{"namespace", "result"},
	)

	registerLegacyClaim sync.Once
	legacyClaimEnabled  atomic.Bool
)

func enableLegacyClaimMetrics() {
	registerLegacyClaim.Do(func() {
		if err := metrics.Registry.Register(sandboxClaimCreationResponses); err != nil {
			klog.ErrorS(err, "failed to register deprecated sandbox claim responses")
			return
		}
		legacyClaimEnabled.Store(true)
	})
}

// incClaimRequestResult keeps the legacy request-level scope of one sample per outer call,
// including failures that happen before any sandbox is bound.
func incClaimRequestResult(namespace, result string) {
	if legacyClaimEnabled.Load() {
		sandboxClaimCreationResponses.WithLabelValues(namespace, result).Inc()
	}
}

// recordSandboxCreations deduplicates instance UIDs across all attempts of one Claim/Clone call.
// A later delivery failure does not change an observed creation outcome.
func recordSandboxCreations(results []claim.SandboxCreationResult) {
	seen := make(map[string]struct{}, len(results))
	for _, result := range results {
		if result.UID == "" {
			continue
		}
		if _, exists := seen[result.UID]; exists {
			continue
		}
		seen[result.UID] = struct{}{}
		outcome := "failure"
		if result.Ready {
			outcome = "success"
		}
		sandboxCreateTotal.WithLabelValues(result.Namespace, outcome).Inc()
		if result.Ready && result.Duration != nil && *result.Duration >= 0 {
			sandboxCreateDuration.WithLabelValues(result.Namespace).Observe(result.Duration.Seconds())
		}
	}
}

func init() {
	metrics.Registry.MustRegister(sandboxFallbackTotal, quotaSourceEventDropTotal,
		sandboxCreateTotal, sandboxCreateDuration, sandboxClaimDuration, sandboxClaimTotal,
		sandboxClaimRetries, sandboxCloneDuration, sandboxCloneTotal)
}
