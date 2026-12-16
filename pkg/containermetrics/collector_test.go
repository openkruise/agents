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

package containermetrics

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/stretchr/testify/require"
)

func TestContainerMetricsScrape(t *testing.T) {
	const pid = 42
	for _, tc := range []struct {
		name       string
		membership string
		mountinfo  string
		files      map[string]string
		env        map[string]string
		want       []string
		wantAbsent []string
	}{
		{
			name:       "v2 private namespace",
			membership: "0::/\n",
			mountinfo:  "32 25 0:28 / MOUNT/unified ro - cgroup2 cgroup rw\n",
			files: map[string]string{
				"unified/cgroup.type":    "domain\n",
				"unified/cpu.stat":       "user_usec 1250000\nusage_usec 2500000\n",
				"unified/memory.current": "400\n",
				"unified/memory.stat":    "anon 100\ninactive_file 150\n",
			},
			want: []string{
				"agents_container_cpu_usage_seconds_total 2.5\n",
				"agents_container_memory_rss_bytes 100\n",
				"agents_container_memory_working_set_bytes 250\n",
			},
		},
		{
			name:       "v1 separated memory and combined CPU controllers",
			membership: "2:cpu,cpuacct:/pod/component\n3:memory:/pod/component\n",
			mountinfo: "32 25 0:28 /pod MOUNT/cpu ro - cgroup cgroup rw,cpu,cpuacct\n" +
				"33 25 0:29 / MOUNT/memory ro - cgroup cgroup rw,memory\n" +
				"34 25 0:29 /pod/comp MOUNT/other ro - cgroup cgroup rw,memory\n",
			files: map[string]string{
				"cpu/cpuacct.usage":                          "8000000000\n",
				"cpu/sidecar/cpuacct.usage":                  "6000000000\n",
				"cpu/component/cpuacct.usage":                "2500000000\n",
				"other/onent/memory.usage_in_bytes":          "700\n",
				"other/onent/memory.stat":                    "total_rss 600\ntotal_inactive_file 10\n",
				"memory/pod/memory.usage_in_bytes":           "1600\n",
				"memory/pod/memory.stat":                     "total_rss 500\ntotal_inactive_file 700\n",
				"memory/pod/sidecar/memory.usage_in_bytes":   "1000\n",
				"memory/pod/sidecar/memory.stat":             "total_rss 400\ntotal_inactive_file 300\n",
				"memory/pod/component/memory.usage_in_bytes": "400\n",
				"memory/pod/component/memory.stat":           "rss 1\ninactive_file 2\ntotal_rss 100\ntotal_inactive_file 150\n",
			},
			want: []string{
				"agents_container_cpu_usage_seconds_total 2.5\n",
				"agents_container_memory_rss_bytes 100\n",
				"agents_container_memory_working_set_bytes 250\n",
			},
		},
		{
			name:       "v2 bind mount rooted at the container and partial failure",
			membership: "0::/pod/component\n",
			mountinfo: "32 25 0:28 / MOUNT/node ro - cgroup2 cgroup rw\n" +
				"33 25 0:28 /pod/component MOUNT/container ro - cgroup2 cgroup rw\n",
			files: map[string]string{
				"node/pod/component/cpu.stat": "usage_usec 5000000\n",
				"container/cpu.stat":          "usage_usec invalid\n",
				"container/memory.current":    "100\n",
				"container/memory.stat":       "anon 10\ninactive_file 150\n",
			},
			want: []string{
				"agents_container_memory_rss_bytes 10\n",
				"agents_container_memory_working_set_bytes 0\n",
			},
			wantAbsent: []string{"agents_container_cpu_usage_seconds_total"},
		},
		{
			name:       "v1 host root is not a container",
			membership: "2:cpu,cpuacct:/\n3:memory:/\n",
			mountinfo: "32 25 0:28 / MOUNT/cpu ro - cgroup cgroup rw,cpu,cpuacct\n" +
				"33 25 0:29 / MOUNT/memory ro - cgroup cgroup rw,memory\n",
			files: map[string]string{
				"cpu/cgroup.sane_behavior":     "0\n",
				"cpu/cpuacct.usage":            "8000000000\n",
				"memory/cgroup.sane_behavior":  "0\n",
				"memory/memory.usage_in_bytes": "1600\n",
				"memory/memory.stat":           "total_rss 500\ntotal_inactive_file 700\n",
			},
			wantAbsent: []string{"agents_container_"},
		},
		{
			name:       "v2 host root is not a container",
			membership: "0::/\n",
			mountinfo:  "32 25 0:28 / MOUNT/unified ro - cgroup2 cgroup rw\n",
			files: map[string]string{
				"unified/cpu.stat": "usage_usec 250000000\n",
			},
			wantAbsent: []string{"agents_container_"},
		},
		{
			name:       "v2 missing working-set input leaves RSS available",
			membership: "0::/pod/component\n",
			mountinfo:  "32 25 0:28 / MOUNT/unified ro - cgroup2 cgroup rw\n",
			files: map[string]string{
				"unified/pod/component/cpu.stat":    "usage_usec 0\n",
				"unified/pod/component/memory.stat": "anon 0\ninactive_file 0\n",
			},
			want: []string{
				"agents_container_cpu_usage_seconds_total 0\n",
				"agents_container_memory_rss_bytes 0\n",
			},
			wantAbsent: []string{"agents_container_memory_working_set_bytes"},
		},
		{
			name:       "v1 missing CPU usage and invalid RSS leave working set available",
			membership: "2:cpuacct:/component\n3:memory:/component\n",
			mountinfo: "32 25 0:28 / MOUNT/cpu ro - cgroup cgroup rw,cpuacct\n" +
				"33 25 0:29 / MOUNT/memory ro - cgroup cgroup rw,memory\n",
			files: map[string]string{
				"memory/component/memory.usage_in_bytes": "400\n",
				"memory/component/memory.stat":           "total_rss invalid\ntotal_inactive_file 150\n",
			},
			want: []string{"agents_container_memory_working_set_bytes 250\n"},
			wantAbsent: []string{
				"agents_container_cpu_usage_seconds_total",
				"agents_container_memory_rss_bytes",
			},
		},
		{
			name:       "v2 missing CPU and inactive-file statistics leaves RSS available",
			membership: "0::/component\n",
			mountinfo:  "32 25 0:28 / MOUNT/unified ro - cgroup2 cgroup rw\n",
			files: map[string]string{
				"unified/component/cpu.stat":       "user_usec 2500000\n",
				"unified/component/memory.current": "400\n",
				"unified/component/memory.stat":    "anon 100\n",
			},
			want: []string{"agents_container_memory_rss_bytes 100\n"},
			wantAbsent: []string{
				"agents_container_cpu_usage_seconds_total",
				"agents_container_memory_working_set_bytes",
			},
		},
		{
			name:       "configured requests and limits with cgroup usage",
			membership: "0::/pod/component\n",
			mountinfo:  "33 25 0:28 /pod/component MOUNT/container ro - cgroup2 cgroup rw\n",
			files: map[string]string{
				"container/cpu.stat":       "usage_usec 2500000\n",
				"container/memory.current": "400\n",
				"container/memory.stat":    "anon 100\ninactive_file 150\n",
			},
			env: map[string]string{
				envCPURequestMillicores: "250",
				envCPULimitMillicores:   "1500",
				envMemoryRequestBytes:   "1024",
				envMemoryLimitBytes:     "4096",
			},
			want: []string{
				"agents_container_cpu_usage_seconds_total 2.5\n",
				"agents_container_memory_rss_bytes 100\n",
				"agents_container_memory_working_set_bytes 250\n",
				"agents_container_cpu_request_cores 0.25\n",
				"agents_container_cpu_limit_cores 1.5\n",
				"agents_container_memory_request_bytes 1024\n",
				"agents_container_memory_limit_bytes 4096\n",
			},
		},
		{
			name:       "partial and invalid resource environment",
			membership: "0::/\n",
			mountinfo:  "32 25 0:28 / MOUNT/unified ro - cgroup2 cgroup rw\n",
			files: map[string]string{
				"unified/cgroup.type": "domain\n",
			},
			env: map[string]string{
				envCPULimitMillicores: "500",
				envMemoryLimitBytes:   "invalid",
			},
			want: []string{
				"agents_container_cpu_limit_cores 0.5\n",
			},
			wantAbsent: []string{
				"agents_container_cpu_request_cores",
				"agents_container_memory_request_bytes",
				"agents_container_memory_limit_bytes",
			},
		},
		{
			name:       "resource metrics survive cgroup lookup failure",
			membership: "0::/\n",
			mountinfo:  "32 25 0:28 / MOUNT/unified ro - cgroup2 cgroup rw\n",
			env: map[string]string{
				envCPURequestMillicores: "1000",
				envCPULimitMillicores:   "2000",
				envMemoryRequestBytes:   "512",
				envMemoryLimitBytes:     "2048",
			},
			want: []string{
				"agents_container_cpu_request_cores 1\n",
				"agents_container_cpu_limit_cores 2\n",
				"agents_container_memory_request_bytes 512\n",
				"agents_container_memory_limit_bytes 2048\n",
			},
			wantAbsent: []string{
				"agents_container_cpu_usage_seconds_total",
				"agents_container_memory_working_set_bytes",
				"agents_container_memory_rss_bytes",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			procRoot := filepath.Join(root, "proc")
			procDir := filepath.Join(procRoot, fmt.Sprint(pid))
			writeFixture(t, procDir, "cgroup", tc.membership)
			writeFixture(t, procDir, "mountinfo", strings.ReplaceAll(tc.mountinfo, "MOUNT", root))
			for file, data := range tc.files {
				writeFixture(t, root, file, data)
			}

			lookupEnv := func(name string) (string, bool) {
				value, ok := tc.env[name]
				return value, ok
			}
			registry := prometheus.NewRegistry()
			registry.MustRegister(&collector{
				procRoot:        procRoot,
				pid:             pid,
				log:             logr.Discard(),
				resourceMetrics: configuredResourceMetrics(lookupEnv, logr.Discard()),
			})
			existing := prometheus.NewGauge(prometheus.GaugeOpts{Name: "existing_metric", Help: "An existing metric."})
			existing.Set(1)
			registry.MustRegister(existing)

			response := httptest.NewRecorder()
			promhttp.HandlerFor(registry, promhttp.HandlerOpts{}).ServeHTTP(
				response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			require.Equal(t, http.StatusOK, response.Code)
			body := response.Body.String()
			require.Contains(t, body, "existing_metric 1\n")
			for _, sample := range tc.want {
				require.Contains(t, body, "\n"+sample)
				name, _, _ := strings.Cut(sample, " ")
				metricType := "gauge"
				if strings.HasSuffix(name, "_total") {
					metricType = "counter"
				}
				require.Contains(t, body, "# TYPE "+name+" "+metricType+"\n")
			}
			for _, metric := range tc.wantAbsent {
				require.NotContains(t, body, metric)
			}
		})
	}
}

func writeFixture(t *testing.T, directory, name, data string) {
	t.Helper()
	file := filepath.Join(directory, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0755))
	require.NoError(t, os.WriteFile(file, []byte(data), 0644))
}
