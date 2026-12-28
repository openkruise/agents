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
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	"github.com/openkruise/agents/pkg/sandboxmetrics"
)

func resetCreationMetrics(t *testing.T) {
	t.Helper()
	reset := func() {
		sandboxClaimTotal.Reset()
		sandboxClaimDuration.Reset()
		sandboxClaimCreationResponses.Reset()
		sandboxCreateTotal.Reset()
		sandboxCreateDuration.Reset()
	}
	reset()
	t.Cleanup(reset)
}

func TestRecordSandboxCreations(t *testing.T) {
	duration, negative, zero := 2*time.Second, -time.Second, time.Duration(0)
	tests := []struct {
		name             string
		results          []claim.SandboxCreationResult
		success, failure float64
		count            uint64
		sum              float64
	}{
		{name: "pool hit or no observed terminal outcome", results: nil},
		{name: "first Ready", results: []claim.SandboxCreationResult{{UID: "a", Ready: true}}, success: 1},
		{name: "startup Failed", results: []claim.SandboxCreationResult{{UID: "a"}}, failure: 1},
		{name: "retries preserve multiple UIDs", results: []claim.SandboxCreationResult{{UID: "a"}, {UID: "b", Ready: true}, {UID: "c", Ready: true}}, success: 2, failure: 1},
		{name: "mutually exclusive outcomes for the same UID", results: []claim.SandboxCreationResult{{UID: "a", Ready: true}, {UID: "a"}, {UID: "a", Ready: true}}, success: 1},
		{name: "duplicate UID after failure is not counted again", results: []claim.SandboxCreationResult{{UID: "a"}, {UID: "a", Ready: true}}, failure: 1},
		{name: "unknown UID is not attributed", results: []claim.SandboxCreationResult{{Ready: true}}},
		{name: "credible first Ready duration is recorded once", results: []claim.SandboxCreationResult{{UID: "a", Ready: true, Duration: &duration}, {UID: "a", Ready: true, Duration: &duration}}, success: 1, count: 1, sum: 2},
		{name: "real zero duration is not missing", results: []claim.SandboxCreationResult{{UID: "a", Ready: true, Duration: &zero}}, success: 1, count: 1},
		{name: "negative duration keeps counter only", results: []claim.SandboxCreationResult{{UID: "a", Ready: true, Duration: &negative}}, success: 1},
		{name: "Failed never records a success duration", results: []claim.SandboxCreationResult{{UID: "a", Duration: &duration}}, failure: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetCreationMetrics(t)
			for i := range tt.results {
				tt.results[i].Namespace = "creation-test"
			}
			recordSandboxCreations(tt.results)
			assert.Equal(t, tt.success, testutil.ToFloat64(sandboxCreateTotal.WithLabelValues("creation-test", "success")))
			assert.Equal(t, tt.failure, testutil.ToFloat64(sandboxCreateTotal.WithLabelValues("creation-test", "failure")))
			hist := creationHistogram(t, sandboxCreateDuration, "creation-test")
			assert.Equal(t, tt.count, hist.GetSampleCount())
			assert.Equal(t, tt.sum, hist.GetSampleSum())
			assert.Zero(t, testutil.CollectAndCount(sandboxClaimTotal), "creation facts do not increase instance claims")
		})
	}
}

func creationHistogram(t *testing.T, histogram *prometheus.HistogramVec, labels ...string) *dto.Histogram {
	t.Helper()
	metric := &dto.Metric{}
	require.NoError(t, histogram.WithLabelValues(labels...).(prometheus.Metric).Write(metric))
	return metric.GetHistogram()
}

func TestRecordSandboxClaims(t *testing.T) {
	claim := func(uid, method, result string) sandboxmetrics.SandboxClaimResult {
		return sandboxmetrics.SandboxClaimResult{UID: uid, Namespace: "claim-test", Method: method, Result: result, Duration: 250 * time.Millisecond}
	}
	hot := claim("a", "hot-start", sandboxmetrics.ClaimResultSuccess)
	anotherHot := claim("b", "hot-start", sandboxmetrics.ClaimResultSuccess)
	cold := claim("c", "cold-start", sandboxmetrics.ClaimResultSuccess)
	failed := claim("d", "cold-start", sandboxmetrics.ClaimResultFailure)
	invalid := hot
	invalid.Duration = -time.Second
	tests := []struct {
		name                                 string
		results                              []sandboxmetrics.SandboxClaimResult
		hotSuccess, coldSuccess, coldFailure float64
	}{
		{name: "a failure before binding produces no instance fact"},
		{name: "two hot claims and one cold claim", results: []sandboxmetrics.SandboxClaimResult{hot, anotherHot, cold}, hotSuccess: 2, coldSuccess: 1},
		{name: "failure after binding plus a successful retry on another instance", results: []sandboxmetrics.SandboxClaimResult{failed, cold}, coldSuccess: 1, coldFailure: 1},
		{name: "each actual binding result counts even for the same UID", results: []sandboxmetrics.SandboxClaimResult{hot, hot}, hotSuccess: 2},
		{name: "failed and successful bindings of the same UID both count", results: []sandboxmetrics.SandboxClaimResult{failed, claim("d", "cold-start", sandboxmetrics.ClaimResultSuccess)}, coldSuccess: 1, coldFailure: 1},
		{name: "missing identity or invalid result is not attributed", results: []sandboxmetrics.SandboxClaimResult{claim("", "hot-start", sandboxmetrics.ClaimResultSuccess), claim("a", "", sandboxmetrics.ClaimResultSuccess), claim("a", "hot-start", "unknown"), invalid}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetCreationMetrics(t)
			sandboxmetrics.RecordSandboxClaims(tt.results, sandboxClaimTotal, sandboxClaimDuration)
			for _, outcome := range []struct {
				method, result string
				count          float64
			}{
				{"hot-start", "success", tt.hotSuccess}, {"cold-start", "success", tt.coldSuccess}, {"cold-start", "failure", tt.coldFailure},
			} {
				counter := testutil.ToFloat64(sandboxClaimTotal.WithLabelValues("claim-test", outcome.result, outcome.method))
				assert.Equal(t, outcome.count, counter)
				hist := creationHistogram(t, sandboxClaimDuration, "claim-test", outcome.result, outcome.method)
				assert.Equal(t, uint64(outcome.count), hist.GetSampleCount())
				assert.Equal(t, outcome.count*0.25, hist.GetSampleSum())
			}
			assert.Zero(t, testutil.CollectAndCount(sandboxCreateTotal))
			assert.Zero(t, testutil.CollectAndCount(sandboxClaimCreationResponses))
		})
	}
}

func TestClaimCreateHistogramContract(t *testing.T) {
	for _, tt := range []struct {
		name      string
		histogram *prometheus.HistogramVec
		labels    []string
		buckets   []float64
	}{
		{"sandbox_claim_duration_seconds", sandboxClaimDuration, []string{"hist-contract", "failure", "hot-start"}, append(prometheus.ExponentialBuckets(0.01, 2, 16), 600, 1200)},
		{"sandbox_create_duration_seconds", sandboxCreateDuration, []string{"hist-contract"}, prometheus.ExponentialBuckets(0.02, 2, 12)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.histogram.WithLabelValues(tt.labels...).Observe(0.25)
			t.Cleanup(func() { tt.histogram.DeleteLabelValues(tt.labels...) })
			reg := prometheus.NewRegistry()
			reg.MustRegister(tt.histogram)
			families, err := reg.Gather()
			require.NoError(t, err)
			require.Len(t, families, 1)
			assert.Equal(t, tt.name, families[0].GetName())
			found := false
			for _, metric := range families[0].Metric {
				labels := map[string]string{}
				for _, label := range metric.Label {
					labels[label.GetName()] = label.GetValue()
				}
				if labels["namespace"] != "hist-contract" {
					continue
				}
				want := map[string]string{"namespace": "hist-contract", "source": "e2b"}
				if tt.name == "sandbox_claim_duration_seconds" {
					want["result"], want["type"] = "failure", "hot-start"
				}
				assert.Equal(t, want, labels)
				found = true
			}
			assert.True(t, found, "the Histogram must export the full set of test labels")
			hist := creationHistogram(t, tt.histogram, tt.labels...)
			var bounds []float64
			for _, bucket := range hist.Bucket {
				bounds = append(bounds, bucket.GetUpperBound())
			}
			assert.Equal(t, tt.buckets, bounds)
		})
	}
}

func TestLegacyClaimResponses(t *testing.T) {
	resetCreationMetrics(t)
	oldRegistry, enabled := metrics.Registry, legacyClaimEnabled.Load()
	t.Cleanup(func() {
		metrics.Registry = oldRegistry
		legacyClaimEnabled.Store(enabled)
		registerLegacyClaim = sync.Once{}
		if enabled {
			registerLegacyClaim.Do(func() {})
		}
	})
	metrics.Registry = prometheus.NewRegistry()
	registerLegacyClaim = sync.Once{}
	legacyClaimEnabled.Store(false)
	NewInfraBuilder(config.SandboxManagerOptions{}).Build()
	incClaimRequestResult("test", "failure")
	require.Zero(t, testutil.CollectAndCount(sandboxClaimCreationResponses))
	for range 2 {
		NewInfraBuilder(config.SandboxManagerOptions{EnableDeprecatedResponseMetrics: true}).Build()
	}
	incClaimRequestResult("test", "success")
	families, err := metrics.Registry.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)
	require.Equal(t, "sandbox_claim_creation_responses", families[0].GetName())
	require.Contains(t, families[0].GetHelp(), "Deprecated request-level claim results")
	require.Equal(t, float64(1), testutil.ToFloat64(sandboxClaimCreationResponses.WithLabelValues("test", "success")))
}
