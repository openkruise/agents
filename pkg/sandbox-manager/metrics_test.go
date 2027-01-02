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

package sandbox_manager

import (
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/openkruise/agents/pkg/sandbox-manager/config"
)

func newTestCounterVec(name string) *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{Name: name}, []string{"namespace", "result"})
}

func TestRegisterCollectors(t *testing.T) {
	dup := newTestCounterVec("test_dup_total")
	tests := []struct {
		name       string
		collectors []prometheus.Collector
		expectErr  bool
		counter    *prometheus.CounterVec
		metricName string
		labels     []string
		migration  string
	}{
		{
			name:       "registers every collector",
			collectors: []prometheus.Collector{newTestCounterVec("test_a_total"), newTestCounterVec("test_b_total")},
		},
		{
			name:       "duplicate collector is rejected",
			collectors: []prometheus.Collector{dup, dup},
			expectErr:  true,
		},
		{
			name: "production Pause request counter", collectors: []prometheus.Collector{sandboxPauseTotal},
			counter: sandboxPauseTotal, metricName: "sandbox_pause_requests_total", labels: []string{"register-test", "success"},
		},
		{
			name: "production Resume request counter", collectors: []prometheus.Collector{sandboxResumeTotal},
			counter: sandboxResumeTotal, metricName: "sandbox_resume_requests_total", labels: []string{"register-test", "success"},
		},
		{
			name: "production Delete request counter", collectors: []prometheus.Collector{sandboxDeleteTotal},
			counter: sandboxDeleteTotal, metricName: "sandbox_delete_requests_total", labels: []string{"register-test", "success"},
		},
		{
			name: "production legacy Pause migration guidance", collectors: []prometheus.Collector{sandboxPauseResponses},
			counter: sandboxPauseResponses, metricName: "sandbox_pause_responses", labels: []string{"register-test", "success"}, migration: "sandbox_pause_requests_total",
		},
		{
			name: "production legacy Resume migration guidance", collectors: []prometheus.Collector{sandboxResumeResponses},
			counter: sandboxResumeResponses, metricName: "sandbox_resume_responses", labels: []string{"register-test", "success"}, migration: "sandbox_resume_requests_total",
		},
		{
			name: "production legacy Delete migration guidance", collectors: []prometheus.Collector{sandboxDeleteResponses},
			counter: sandboxDeleteResponses, metricName: "sandbox_delete_responses", labels: []string{"register-test", "success"}, migration: "sandbox_delete_requests_total",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			err := registerCollectors(reg, tt.collectors...)
			if tt.expectErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tt.counter == nil {
				for _, collector := range tt.collectors {
					counter, ok := collector.(*prometheus.CounterVec)
					require.True(t, ok)
					counter.WithLabelValues("register-test", "success").Inc()
				}
				families, err := reg.Gather()
				require.NoError(t, err)
				assert.Len(t, families, len(tt.collectors), "every collector must be registered and exposed")
				return
			}
			tt.counter.WithLabelValues(tt.labels...).Inc()
			t.Cleanup(func() {
				assert.True(t, tt.counter.DeleteLabelValues(tt.labels...), "remove the test series from the production collector")
			})
			families, err := reg.Gather()
			require.NoError(t, err)
			require.Len(t, families, 1)
			assert.Equal(t, tt.metricName, families[0].GetName())
			if tt.migration != "" {
				assert.Contains(t, families[0].GetHelp(), "Deprecated: use "+tt.migration)
			}
			if strings.HasSuffix(tt.metricName, "_requests_total") {
				assert.Contains(t, families[0].GetHelp(), "including failures and no-ops")
			}
			found := false
			for _, metric := range families[0].Metric {
				labels := map[string]string{}
				for _, label := range metric.Label {
					labels[label.GetName()] = label.GetValue()
				}
				if labels["namespace"] != "register-test" {
					continue
				}
				want := map[string]string{"namespace": "register-test", "result": "success", "source": "e2b"}
				assert.Equal(t, want, labels)
				require.NotNil(t, metric.Counter)
				assert.Equal(t, float64(1), metric.GetCounter().GetValue())
				found = true
			}
			assert.True(t, found, "the exported metrics must include this test's counter series")
		})
	}
}

func isolateResponseMetrics(t *testing.T) {
	t.Helper()
	oldRegistry, oldEnabled := metrics.Registry, deprecatedResponseMetricsEnabled.Load()
	metrics.Registry = prometheus.NewRegistry()
	metrics.Registry.MustRegister(sandboxDeleteTotal)
	registerDeprecatedOnce = sync.Once{}
	deprecatedResponseMetricsEnabled.Store(false)
	t.Cleanup(func() {
		metrics.Registry = oldRegistry
		deprecatedResponseMetricsEnabled.Store(oldEnabled)
		registerDeprecatedOnce = sync.Once{}
		if oldEnabled {
			registerDeprecatedOnce.Do(func() {})
		}
		sandboxDeleteTotal.DeleteLabelValues("metrics-test", "success")
		sandboxDeleteResponses.DeleteLabelValues("metrics-test", "success")
	})
}

type resultCounterLabels struct {
	namespace string
	result    string
}

// Observe backend collectors through the same registry exposed by the Manager.
type creationSamples struct {
	counters map[string]map[resultCounterLabels]float64
	claims   map[[3]string]uint64
}

func readCreationSamples(t *testing.T) creationSamples {
	t.Helper()
	families, err := metrics.Registry.Gather()
	require.NoError(t, err)
	samples := creationSamples{counters: map[string]map[resultCounterLabels]float64{}, claims: map[[3]string]uint64{}}
	samples.counters["sandbox_claim_creation_responses"] = map[resultCounterLabels]float64{}
	for _, family := range families {
		name := family.GetName()
		switch name {
		case "sandbox_claim_creation_responses", "sandbox_claim_total", "sandbox_create_total", "sandbox_clone_total", "sandbox_delete_requests_total", "sandbox_claim_duration_seconds":
		default:
			continue
		}
		sums := map[resultCounterLabels]float64{}
		for _, metric := range family.Metric {
			labels := map[string]string{}
			for _, label := range metric.Label {
				labels[label.GetName()] = label.GetValue()
			}
			require.Equal(t, "e2b", labels["source"])
			key := resultCounterLabels{labels["namespace"], labels["result"]}
			if metric.Histogram != nil {
				samples.claims[[3]string{key.namespace, key.result, labels["type"]}] = metric.GetHistogram().GetSampleCount()
			} else if count := metric.GetCounter().GetValue(); count != 0 {
				sums[key] += count
			}
		}
		samples.counters[name] = sums
	}
	return samples
}

func (s creationSamples) count(name, namespace, result string) float64 {
	return s.counters[name][resultCounterLabels{namespace, result}]
}

func TestRequestHistogramContract(t *testing.T) {
	for _, tt := range []struct {
		name      string
		histogram *prometheus.HistogramVec
		labels    []string
		buckets   []float64
	}{
		{"sandbox_pause_request_duration_seconds", sandboxPauseDuration, []string{"hist-contract"}, prometheus.ExponentialBuckets(0.02, 2, 12)},
		{"sandbox_resume_request_duration_seconds", sandboxResumeDuration, []string{"hist-contract"}, prometheus.ExponentialBuckets(0.02, 2, 12)},
		{"sandbox_delete_request_duration_seconds", sandboxDeleteDuration, []string{"hist-contract"}, prometheus.ExponentialBuckets(0.02, 2, 12)},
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
				assert.Equal(t, want, labels)
				found = true
			}
			assert.True(t, found, "the Histogram must export the full set of test labels")
			metric := &dto.Metric{}
			require.NoError(t, tt.histogram.WithLabelValues(tt.labels...).(prometheus.Metric).Write(metric))
			hist := metric.GetHistogram()
			var bounds []float64
			for _, bucket := range hist.Bucket {
				bounds = append(bounds, bucket.GetUpperBound())
			}
			assert.Equal(t, tt.buckets, bounds)
		})
	}
}

func TestBuildExposesDeprecatedResponseMetrics(t *testing.T) {
	tests := []struct {
		name    string
		enabled bool
	}{
		{name: "deprecated metrics enabled", enabled: true},
		{name: "deprecated metrics disabled", enabled: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateResponseMetrics(t)
			opts := config.SandboxManagerOptions{EnableDeprecatedResponseMetrics: tt.enabled}
			// Build twice to confirm the registration is not repeated.
			for range 2 {
				_, err := NewSandboxManagerBuilder(opts).WithCustomInfra(withTestInfra(t, config.SandboxManagerOptions{})).Build()
				require.NoError(t, err)
			}

			incResult(sandboxDeleteTotal, sandboxDeleteResponses, "metrics-test", "success")
			if tt.enabled {
				assert.Equal(t, float64(1), testutil.ToFloat64(sandboxDeleteResponses.WithLabelValues("metrics-test", "success")))
			}
			families, err := metrics.Registry.Gather()
			require.NoError(t, err)
			exported := map[string]bool{}
			for _, family := range families {
				exported[family.GetName()] = true
				for _, metric := range family.Metric {
					foundSource := false
					for _, label := range metric.Label {
						if label.GetName() == "source" {
							assert.Equal(t, "e2b", label.GetValue())
							foundSource = true
						}
					}
					assert.True(t, foundSource)
				}
			}
			assert.True(t, exported["sandbox_delete_requests_total"])
			assert.Equal(t, tt.enabled, exported["sandbox_delete_responses"])
		})
	}
}
