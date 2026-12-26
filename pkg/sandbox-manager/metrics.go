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

package sandbox_manager // Shared with api.go

import (
	"sync"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Values of the shared result label on the sandbox-manager operation counters.
const (
	metricResultSuccess = "success"
	metricResultFailure = "failure"
)

var (
	// sandboxPauseDuration tracks the time of sandbox pause operations
	sandboxPauseDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:        "sandbox_pause_request_duration_seconds",
			Help:        "Duration in seconds of successful sandbox-manager pause requests, including no-ops; not CR condition transition duration",
			ConstLabels: prometheus.Labels{"source": "e2b"},
			Buckets:     prometheus.ExponentialBuckets(0.02, 2, 12), // 20ms -> ~41s
		},
		[]string{"namespace"},
	)

	// sandboxPauseTotal tracks total pause requests and their results
	sandboxPauseTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "sandbox_pause_requests_total",
			Help:        "Total number of sandbox-manager pause requests and their results, including failures and no-ops",
			ConstLabels: prometheus.Labels{"source": "e2b"},
		},
		[]string{"namespace", "result"},
	)

	// sandboxPauseResponses tracks total pause requests and their results.
	//
	// Deprecated: migrated to sandbox_pause_requests_total. Only recorded and exposed when
	// --enable-deprecated-response-metrics is set; will be removed in a future release.
	sandboxPauseResponses = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "sandbox_pause_responses",
			Help:        "Deprecated: use sandbox_pause_requests_total. Total number of sandbox-manager pause requests and their results, including failures and no-ops",
			ConstLabels: prometheus.Labels{"source": "e2b"},
		},
		[]string{"namespace", "result"},
	)

	// sandboxResumeDuration tracks the time of sandbox resume operations
	sandboxResumeDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:        "sandbox_resume_request_duration_seconds",
			Help:        "Duration in seconds of successful sandbox-manager resume requests, including no-ops; not CR condition transition duration",
			ConstLabels: prometheus.Labels{"source": "e2b"},
			Buckets:     prometheus.ExponentialBuckets(0.02, 2, 12), // 20ms -> ~41s
		},
		[]string{"namespace"},
	)

	// sandboxResumeTotal tracks total resume requests and their results
	sandboxResumeTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "sandbox_resume_requests_total",
			Help:        "Total number of sandbox-manager resume requests and their results, including failures and no-ops",
			ConstLabels: prometheus.Labels{"source": "e2b"},
		},
		[]string{"namespace", "result"},
	)

	// sandboxResumeResponses tracks total resume requests and their results.
	//
	// Deprecated: migrated to sandbox_resume_requests_total. Only recorded and exposed when
	// --enable-deprecated-response-metrics is set; will be removed in a future release.
	sandboxResumeResponses = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "sandbox_resume_responses",
			Help:        "Deprecated: use sandbox_resume_requests_total. Total number of sandbox-manager resume requests and their results, including failures and no-ops",
			ConstLabels: prometheus.Labels{"source": "e2b"},
		},
		[]string{"namespace", "result"},
	)

	// sandboxDeleteTotal tracks total delete requests and their results
	sandboxDeleteTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "sandbox_delete_requests_total",
			Help:        "Total number of sandbox-manager delete requests and their results, including failures and no-ops",
			ConstLabels: prometheus.Labels{"source": "e2b"},
		},
		[]string{"namespace", "result"},
	)

	// sandboxDeleteResponses tracks total delete requests and their results.
	//
	// Deprecated: migrated to sandbox_delete_requests_total. Only recorded and exposed when
	// --enable-deprecated-response-metrics is set; will be removed in a future release.
	sandboxDeleteResponses = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "sandbox_delete_responses",
			Help:        "Deprecated: use sandbox_delete_requests_total. Total number of sandbox-manager delete requests and their results, including failures and no-ops",
			ConstLabels: prometheus.Labels{"source": "e2b"},
		},
		[]string{"namespace", "result"},
	)

	// sandboxDeleteDuration tracks the time of sandbox delete operations
	sandboxDeleteDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:        "sandbox_delete_request_duration_seconds",
			Help:        "Duration in seconds of successful sandbox-manager delete requests, including no-ops; not instance deletion duration",
			ConstLabels: prometheus.Labels{"source": "e2b"},
			Buckets:     prometheus.ExponentialBuckets(0.02, 2, 12), // 20ms -> ~41s
		},
		[]string{"namespace"},
	)

	// --- Route sync metrics ---

	// sandboxRouteSyncDuration tracks route synchronization duration
	sandboxRouteSyncDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:        "sandbox_route_sync_duration_seconds",
			Help:        "Route synchronization duration in seconds",
			ConstLabels: prometheus.Labels{"source": "e2b"},
			Buckets:     prometheus.ExponentialBuckets(0.02, 2, 12), // 20ms -> ~41s
		},
		[]string{"namespace", "type"},
	)

	// SandboxRouteSyncTotal tracks total route sync operations by type and result
	sandboxRouteSyncTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name:        "sandbox_route_sync_total",
			Help:        "Total number of route sync operations",
			ConstLabels: prometheus.Labels{"source": "e2b"},
		},
		[]string{"namespace", "type", "result"},
	)
)

// deprecatedResponseCounters lists the legacy *_responses counters. They are
// only registered, and only incremented, once registerDeprecatedResponseMetrics
// has enabled them.
var deprecatedResponseCounters = []prometheus.Collector{
	sandboxPauseResponses,
	sandboxResumeResponses,
	sandboxDeleteResponses,
}

// registerDeprecatedOnce guards the process-wide registry: a builder may be
// built more than once in a process, but a collector can be registered only once.
var registerDeprecatedOnce sync.Once

// deprecatedResponseMetricsEnabled reports whether the deprecated *_responses
// counters are exported. It gates incResult so that a disabled legacy counter
// costs nothing: no label lookup, no increment, and no child series kept alive
// for a metric nobody can scrape. The scope is process-global for the same
// reason the registration is: the /metrics registry is process-global.
var deprecatedResponseMetricsEnabled atomic.Bool

// registerDeprecatedResponseMetrics exposes the deprecated *_responses counters
// on the controller-runtime registry. Registration is process-global because the
// /metrics registry is, so the first caller wins for the lifetime of the process.
func registerDeprecatedResponseMetrics() {
	registerDeprecatedOnce.Do(func() {
		if err := registerCollectors(metrics.Registry, deprecatedResponseCounters...); err != nil {
			klog.ErrorS(err, "failed to register deprecated sandbox *_responses metrics")
			return
		}
		deprecatedResponseMetricsEnabled.Store(true)
	})
}

// registerCollectors registers every collector and returns the first error.
func registerCollectors(reg prometheus.Registerer, collectors ...prometheus.Collector) error {
	for _, c := range collectors {
		if err := reg.Register(c); err != nil {
			return err
		}
	}
	return nil
}

// incResult increments the canonical *_total counter for one operation result.
// The deprecated *_responses alias is only incremented while it is exported;
// disabling it stops the duplicate bookkeeping, not the operation count.
func incResult(total, deprecated *prometheus.CounterVec, namespace, result string) {
	total.WithLabelValues(namespace, result).Inc()
	if deprecatedResponseMetricsEnabled.Load() {
		deprecated.WithLabelValues(namespace, result).Inc()
	}
}

func init() {
	// Register custom metrics with the global prometheus registry. The deprecated
	// *_responses counters are registered separately by registerDeprecatedResponseMetrics.
	metrics.Registry.MustRegister(sandboxPauseDuration, sandboxPauseTotal,
		sandboxResumeDuration, sandboxResumeTotal,
		sandboxDeleteTotal,
		sandboxDeleteDuration,
		// Route sync
		sandboxRouteSyncDuration, sandboxRouteSyncTotal,
	)
}
